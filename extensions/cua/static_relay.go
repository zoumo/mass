package cua

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zoumo/mass/internal/httpaddress"
)

type StaticRelayOptions struct {
	RelayURL        string
	CAFile          string
	AdminTokenFile  string
	AccessTokenFile string
}

// StaticRelay holds the Core-wide static Relay connection and credentials.
// Registration and availability remain owned by the Relay.
type StaticRelay struct {
	url         *url.URL
	client      *http.Client
	adminToken  string
	accessToken string
}

func NewStaticRelay(options StaticRelayOptions) (*StaticRelay, error) {
	relay, err := httpaddress.ParseBaseURL(options.RelayURL)
	if err != nil || !httpaddress.ValidAuthority(relay.Host) {
		return nil, errors.New("relayURL must be an HTTP or HTTPS base URL without credentials, a query, or a fragment")
	}
	host := relay.Hostname()
	if relay.Scheme == "http" && !strings.EqualFold(host, "localhost") && !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("relayURL must use HTTPS outside loopback")
	}
	adminToken, err := readToken(options.AdminTokenFile)
	if err != nil {
		return nil, fmt.Errorf("auth.adminTokenFile: %w", err)
	}
	accessToken, err := readToken(options.AccessTokenFile)
	if err != nil {
		return nil, fmt.Errorf("auth.accessTokenFile: %w", err)
	}
	if adminToken == accessToken {
		return nil, errors.New("auth.adminTokenFile and auth.accessTokenFile must contain distinct tokens")
	}
	client, err := newProcessHTTPClient(options.CAFile)
	if err != nil {
		return nil, fmt.Errorf("caFile: %w", err)
	}
	return &StaticRelay{url: relay, client: client, adminToken: adminToken, accessToken: accessToken}, nil
}

func (r *StaticRelay) CloseIdleConnections() {
	r.client.CloseIdleConnections()
}

type onlineComputer struct {
	ID     string `json:"computer_id"`
	Name   string `json:"name,omitempty"`
	Online bool   `json:"online"`
}

type computerDirectory struct {
	Computers []onlineComputer `json:"computers"`
}

func (r *StaticRelay) listComputers(ctx context.Context) (computerDirectory, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url.JoinPath("relay/v1/machines").String(), http.NoBody)
	if err != nil {
		return computerDirectory{}, errors.New("cannot prepare Relay directory request")
	}
	req.Header.Set("Authorization", "Bearer "+r.adminToken)
	response, err := r.client.Do(req)
	if err != nil {
		return computerDirectory{}, errors.New("cannot reach the Relay directory")
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return computerDirectory{}, errors.New("the Relay directory rejected the administrator credential")
	case response.StatusCode >= 300 && response.StatusCode < 400:
		return computerDirectory{}, errors.New("the Relay directory returned a redirect")
	case response.StatusCode != http.StatusOK:
		return computerDirectory{}, fmt.Errorf("cannot reach the Relay directory (HTTP %d)", response.StatusCode)
	}

	const maxDirectoryBytes = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxDirectoryBytes+1))
	if err != nil || len(raw) > maxDirectoryBytes {
		return computerDirectory{}, errors.New("cannot read Relay directory response")
	}
	// The static directory contains only machines with live Relay connections.
	var rows []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	invalid := errors.New("invalid machine directory from the Relay")
	if err := json.Unmarshal(raw, &rows); err != nil || rows == nil {
		return computerDirectory{}, invalid
	}
	computers := make([]onlineComputer, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	redact := strings.NewReplacer(r.adminToken, "[redacted]", r.accessToken, "[redacted]")
	for _, row := range rows {
		if !machineIDPattern.MatchString(row.ID) || row.ID == r.adminToken || row.ID == r.accessToken {
			return computerDirectory{}, invalid
		}
		if _, duplicate := seen[row.ID]; duplicate {
			return computerDirectory{}, invalid
		}
		seen[row.ID] = struct{}{}
		name := redact.Replace(row.Name)
		computers = append(computers, onlineComputer{ID: row.ID, Name: name, Online: true})
	}
	slices.SortFunc(computers, func(a, b onlineComputer) int { return strings.Compare(a.ID, b.ID) })
	return computerDirectory{Computers: computers}, nil
}

// resolveComputer checks the authenticated directory for each new operation.
// A returned computer may be kept for operations on an existing PTY handle.
func (r *StaticRelay) resolveComputer(ctx context.Context, id *string) (*computer, error) {
	directory, err := r.listComputers(ctx)
	if err != nil {
		return nil, err
	}
	if id == nil {
		switch len(directory.Computers) {
		case 0:
			return nil, errors.New("no computers are online")
		case 1:
			id = &directory.Computers[0].ID
		default:
			return nil, errors.New("computer_id is required when multiple computers are online")
		}
	}
	if !slices.ContainsFunc(directory.Computers, func(item onlineComputer) bool { return item.ID == *id }) {
		return nil, errors.New("computer_id is unknown or offline")
	}
	return &computer{id: *id, url: r.url.JoinPath("m", *id), token: r.accessToken}, nil
}

// RegisterTools installs the Relay tools on a fresh MCP server for one session.
// A non-nil cleanup runs after that session's tool calls have drained.
func (r *StaticRelay) RegisterTools(server *mcp.Server) func() error {
	r.registerDesktopTools(server)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_computers",
		Description: "List the computers currently connected to the Relay.",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, computerDirectory, error) {
		directory, err := r.listComputers(ctx)
		return nil, directory, err
	})
	r.registerShortCommand(server)
	return registerPTY(server, newPTYSession(nil, r))
}
