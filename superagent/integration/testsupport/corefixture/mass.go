package corefixture

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/zoumo/mass/massd/pkg/massd"
	"github.com/zoumo/mass/massd/pkg/transport"
)

func (f *Fixture) ensureMASS() {
	f.t.Helper()
	raw, err := os.ReadFile(f.Config)
	require.NoError(f.t, err)
	var fields map[string]any
	if yaml.Unmarshal(raw, &fields) != nil {
		return
	}
	for name := range fields {
		if strings.EqualFold(name, "massd") {
			return
		}
	}
	if f.defaultMASS == "" {
		const token = "fixture-massd-token-only"
		tokenFile := filepath.Join(f.Dir, "fixture-mass.token")
		WriteFile(f.t, tokenFile, token)
		instance, err := massd.Start(f.t.Context(), massd.Options{
			DataDir:              filepath.Join(f.Dir, "fixture-mass"),
			ExplicitRuntimesOnly: true,
			Transport:            transport.Options{Token: token, WriteTimeout: time.Second, FixtureV7Methods: true},
		})
		require.NoError(f.t, err)
		f.t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(f.t.Context()), 5*time.Second)
			defer cancel()
			require.NoError(f.t, instance.Shutdown(ctx))
		})
		server := httptest.NewServer(instance.Handler())
		f.t.Cleanup(server.Close)
		f.defaultMASS = fmt.Sprintf("\nmassd:\n  endpoint: %q\n  tokenFile: %q\n", "ws"+strings.TrimPrefix(server.URL, "http")+"/jsonrpc", tokenFile)
	}
	WriteFile(f.t, f.Config, string(raw)+f.defaultMASS)
}
