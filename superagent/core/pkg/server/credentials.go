package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/zoumo/mass/internal/httpaddress"
	corehttp "github.com/zoumo/mass/superagent/core/pkg/http"
	mcppkg "github.com/zoumo/mass/superagent/core/pkg/mcp"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
	"github.com/zoumo/mass/superagent/core/pkg/triggeridentity"
)

const (
	credentialsDir     = "credentials"
	adminTokenFile     = "admin.token"
	triggerTokenFile   = "triggers.token"
	mcpBridgeTokenFile = mcppkg.BridgeTokenFileName
)

type instanceCredentials struct {
	adminToken     string
	triggerToken   string
	triggerHash    [32]byte
	mcpBridgeToken string
	mcpBridgeHash  [32]byte
}

// AdminTokenPath locates the instance admin token without initializing Core.
func (c Config) AdminTokenPath() string {
	return filepath.Join(c.DataDir, credentialsDir, adminTokenFile)
}

// MCPBridgeTokenPath locates the Code Mode MCP bridge token file.
func (c Config) MCPBridgeTokenPath() string {
	return filepath.Join(c.DataDir, credentialsDir, mcpBridgeTokenFile)
}

// MCPBridgeConfigPath locates the dynamic Code Mode MCP discovery file.
func (c Config) MCPBridgeConfigPath() string {
	return filepath.Join(c.DataDir, mcppkg.BridgeFileName)
}

func (c Config) credentialsPath() string { return filepath.Join(c.DataDir, credentialsDir) }

// ReadOperatorToken also accepts explicitly provisioned token files for remote calls.
func ReadOperatorToken(path string) (string, error) {
	token, err := readCredential(path, adminTokenFile, false)
	if errors.Is(err, os.ErrNotExist) {
		return "", model.Problem("invalid_argument", "admin.token is missing")
	}
	return token, err
}

// ReadTriggerToken reads Core's credential after a supervised Core reports ready.
func (c Config) ReadTriggerToken() (string, error) {
	credentials, err := c.loadCredentials(false)
	return credentials.triggerToken, err
}

// CheckUpstreamToken keeps a supervised adapter's native credential separate from Core credentials.
func (c Config) CheckUpstreamToken(token, triggerToken string) error {
	admin, err := ReadOperatorToken(c.AdminTokenPath())
	if err != nil {
		return err
	}
	external := MassdConfig{}
	if c.Massd != nil {
		external = *c.Massd
		if err := external.loadToken(); err != nil {
			return err
		}
	}
	bridge, err := readCredential(c.MCPBridgeTokenPath(), mcpBridgeTokenFile, true)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if token == triggerToken || token == admin || (bridge != "" && token == bridge) || token == external.token || strings.HasPrefix(token, roleTokenPrefix+"_") {
		return errors.New("native service credentials must be distinct from Core credentials")
	}
	return nil
}

func (s *Server) checkGitHubCredential(w http.ResponseWriter, request *http.Request) {
	token, bearer := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !matchesCoreHost(request.Host, s.supervisorHost) || request.Header.Get("Origin") != "" ||
		request.Header.Get("Sec-Fetch-Site") != "" || !bearer || !s.credentials.acceptsTriggerToken(token) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if !s.admitting.Load() || s.config.Massd == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	candidate, err := io.ReadAll(http.MaxBytesReader(w, request.Body, corehttp.GitHubCredentialSize))
	if err != nil || len(candidate) != corehttp.GitHubCredentialSize {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	mass := s.config.Massd
	tokenDigest := sha256.Sum256([]byte(mass.token))
	pathDigest := sha256.Sum256([]byte(mass.TokenFile))
	if (mass.token != "" && subtle.ConstantTimeCompare(candidate[:sha256.Size], tokenDigest[:]) == 1) ||
		(mass.TokenFile != "" && subtle.ConstantTimeCompare(candidate[sha256.Size:], pathDigest[:]) == 1) {
		w.WriteHeader(http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Core must hold the data directory lock when create is true.
func (c Config) loadCredentials(create bool) (instanceCredentials, error) {
	var credentials instanceCredentials
	dir := c.credentialsPath()
	if create {
		if err := os.Mkdir(dir, 0o700); err == nil {
			if err := os.Chmod(dir, 0o700); err != nil {
				return credentials, model.Problem("unavailable", "cannot set Core credentials directory permissions")
			}
			if err := syncCredentialDirectory(c.DataDir); err != nil {
				return credentials, err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return credentials, model.Problem("unavailable", "cannot create Core credentials directory")
		}
	}
	if err := storage.CheckSubdirectory(dir, credentialsDir, true); err != nil {
		return credentials, err
	}
	externalToken := ""
	if c.Massd != nil {
		externalToken = c.Massd.token
	}
	for _, file := range []struct {
		name     string
		value    *string
		optional bool
	}{
		{adminTokenFile, &credentials.adminToken, false},
		{triggerTokenFile, &credentials.triggerToken, false},
		{mcpBridgeTokenFile, &credentials.mcpBridgeToken, !create},
	} {
		path := filepath.Join(dir, file.name)
		token, err := readCredential(path, file.name, true)
		if create && errors.Is(err, os.ErrNotExist) {
			token, err = createCredential(path)
		}
		if errors.Is(err, os.ErrNotExist) {
			if file.optional {
				continue
			}
			return instanceCredentials{}, model.Problem("invalid_argument", file.name+" is missing")
		}
		if err != nil {
			return instanceCredentials{}, err
		}
		if token == externalToken || strings.HasPrefix(token, roleTokenPrefix+"_") {
			return instanceCredentials{}, model.Problem("invalid_argument", "Core credentials must be distinct from role MCP and external MASS credentials")
		}
		*file.value = token
	}
	if credentials.adminToken == credentials.triggerToken ||
		(credentials.mcpBridgeToken != "" && (credentials.adminToken == credentials.mcpBridgeToken ||
			credentials.triggerToken == credentials.mcpBridgeToken)) {
		return instanceCredentials{}, model.Problem("invalid_argument", "admin.token, triggers.token, and mcp-bridge.token must contain distinct tokens")
	}
	credentials.triggerHash = sha256.Sum256([]byte(credentials.triggerToken))
	if credentials.mcpBridgeToken != "" {
		credentials.mcpBridgeHash = sha256.Sum256([]byte(credentials.mcpBridgeToken))
	}
	return credentials, nil
}

func (c instanceCredentials) acceptsTriggerToken(token string) bool {
	hash := sha256.Sum256([]byte(token))
	return c.triggerToken != "" && subtle.ConstantTimeCompare(hash[:], c.triggerHash[:]) == 1
}

func (c instanceCredentials) acceptsMCPBridgeToken(token string) bool {
	hash := sha256.Sum256([]byte(token))
	return c.mcpBridgeToken != "" && subtle.ConstantTimeCompare(hash[:], c.mcpBridgeHash[:]) == 1
}

func readCredential(path, name string, instance bool) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", os.ErrNotExist
	}
	invalid := model.Problem("invalid_argument", name+" must be a readable private regular file")
	if instance {
		invalid = model.Problem("invalid_argument", name+" must be a readable regular file with mode 0600")
	}
	if err != nil {
		return "", invalid
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || (instance && info.Mode().Perm() != 0o600) {
		return "", invalid
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return "", invalid
	}
	token := strings.TrimSpace(string(data))
	if !triggeridentity.ValidToken(token) {
		return "", model.Problem("invalid_argument", name+" requires at least 32 bytes without whitespace or control characters")
	}
	return token, nil
}

func createCredential(path string) (string, error) {
	var entropy [32]byte
	rand.Read(entropy[:])
	token := base64.RawURLEncoding.EncodeToString(entropy[:])
	dir := filepath.Dir(path)
	failure := model.Problem("unavailable", "cannot write Core credential "+filepath.Base(path))
	temp, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return "", failure
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return "", failure
	}
	_, writeErr := temp.WriteString(token + "\n")
	syncErr := temp.Sync()
	closeErr := temp.Close()
	if errors.Join(writeErr, syncErr, closeErr) != nil {
		return "", failure
	}
	// Publish the complete file atomically without replacing a provisioned token.
	if err := os.Link(temp.Name(), path); err != nil {
		return "", failure
	}
	if err := os.Remove(temp.Name()); err != nil {
		return "", failure
	}
	if err := syncCredentialDirectory(dir); err != nil {
		return "", err
	}
	return token, nil
}

func syncCredentialDirectory(path string) error {
	return syncDirectory(path, "Core credentials directory")
}

func syncDirectory(path, label string) error {
	dir, err := os.Open(path)
	if err == nil {
		defer dir.Close()
		err = dir.Sync()
	}
	if err != nil {
		return model.Problem("unavailable", "cannot sync "+label)
	}
	return nil
}

func originFromHostPort(host, port string) *url.URL {
	ip := net.ParseIP(host)
	if host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}
	return &url.URL{Scheme: "http", Host: net.JoinHostPort(host, port)}
}

func (c Config) mcpBridgeOrigin(listenerAddr net.Addr) (string, error) {
	if c.ExternalURL != "" {
		u, err := httpaddress.ParseOrigin(c.ExternalURL)
		if err != nil {
			return "", model.Problem("invalid_argument", "externalURL "+err.Error())
		}
		return u.String(), nil
	}
	if listenerAddr == nil {
		return "", model.Problem("unavailable", "Core listener address is unavailable")
	}
	host, port, err := net.SplitHostPort(listenerAddr.String())
	if err != nil {
		return "", model.Problem("unavailable", "Core listener address is invalid")
	}
	return originFromHostPort(host, port).String(), nil
}

func (c Config) writeMCPBridgeConfig(listenerAddr net.Addr) error {
	coreURL, err := c.mcpBridgeOrigin(listenerAddr)
	if err != nil {
		return err
	}
	tokenFile, err := filepath.Abs(c.MCPBridgeTokenPath())
	if err != nil {
		return model.Problem("unavailable", "cannot resolve MCP bridge token path")
	}
	payload, err := json.Marshal(mcppkg.BridgeConfig{CoreURL: coreURL, TokenFile: tokenFile})
	if err != nil {
		return model.Problem("unavailable", "cannot encode MCP bridge configuration")
	}
	target := c.MCPBridgeConfigPath()
	dir := filepath.Dir(target)
	failure := model.Problem("unavailable", "cannot write "+mcppkg.BridgeFileName)
	temp, err := os.CreateTemp(dir, ".mcp-bridge-*")
	if err != nil {
		return failure
	}
	defer func() { _ = os.Remove(temp.Name()) }()
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return failure
	}
	_, writeErr := temp.Write(append(payload, '\n'))
	syncErr := temp.Sync()
	closeErr := temp.Close()
	if errors.Join(writeErr, syncErr, closeErr) != nil {
		return failure
	}
	if err := os.Rename(temp.Name(), target); err != nil {
		return failure
	}
	return syncDirectory(dir, "Core data directory")
}
