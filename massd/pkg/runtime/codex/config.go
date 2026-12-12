package codex

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"

	agentcodex "github.com/zoumo/agent-sdk-go/agent/codex"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func parse(config runtime.Config) (options, error) {
	if value, found := config["connect"]; found {
		endpoint, _ := value.(map[string]any)
		address, _ := endpoint["url"].(string)
		if len(config) != 1 || len(endpoint) != 1 || !validEndpoint(address, false) {
			return options{}, errors.New("connect requires only a valid Unix, loopback WS or WSS URL")
		}
		return options{connect: agentcodex.Endpoint(address)}, nil
	}
	launch, err := runtime.ParseProcessConfig(config)
	if err != nil {
		return options{}, err
	}
	if launch.Listen != "" && !validEndpoint(launch.Listen, true) {
		return options{}, errors.New("listen requires an absolute Unix socket or ws://loopback-IP:port")
	}
	for _, arg := range launch.Args {
		flag, _, _ := strings.Cut(arg, "=")
		if flag == "--stdio" || flag == "--listen" || strings.HasPrefix(flag, "--ws-") {
			return options{}, errors.New("transport flags are reserved for launch.listen")
		}
	}
	return options{ProcessConfig: launch}, nil
}

func validEndpoint(address string, listen bool) bool {
	endpoint, err := url.Parse(address)
	if err != nil || endpoint.User != nil || endpoint.Opaque != "" || strings.ContainsAny(address, "?#") || strings.ContainsRune(endpoint.Path, 0) {
		return false
	}
	if endpoint.Scheme == "unix" {
		return strings.HasPrefix(address, "unix:///") && endpoint.Host == "" && len(endpoint.Path) > 1
	}
	host := endpoint.Hostname()
	if host == "" || strings.HasSuffix(endpoint.Host, ":") {
		return false
	}
	if endpoint.Port() != "" {
		port, err := strconv.ParseUint(endpoint.Port(), 10, 16)
		if err != nil || port == 0 {
			return false
		}
	}
	loopback := net.ParseIP(host).IsLoopback()
	if listen {
		return endpoint.Scheme == "ws" && loopback && endpoint.Port() != "" && endpoint.Path == ""
	}
	return endpoint.Scheme == "wss" || endpoint.Scheme == "ws" && (loopback || strings.EqualFold(host, "localhost"))
}
