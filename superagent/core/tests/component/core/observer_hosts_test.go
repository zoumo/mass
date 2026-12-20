package core_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestReadAllowedHostsConfig(t *testing.T) {
	f := corefixture.New(t)
	base, err := os.ReadFile(f.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, f.Config, string(base)+"readAllowedHosts: [observer.example.com:5970, other.example.com, 192.0.2.10:5970, '[2001:db8::10]:5970', '[::1]']\n")
	config, err := coreserver.LoadConfig(f.Config)
	require.NoError(t, err)
	require.Equal(t, []string{"observer.example.com:5970", "other.example.com", "192.0.2.10:5970", "[2001:db8::10]:5970", "[::1]"}, config.ReadAllowedHosts)

	for _, invalid := range []string{
		"observer.example.com",
		"[true]",
		"[123]",
		"['']",
		"['*.example.com:5970']",
		"[http://observer.example.com:5970]",
		"[observer.example.com/observer/]",
		"[user@observer.example.com]",
		"[observer.example.com:]",
		"[observer.example.com:0]",
		"[observer.example.com:080]",
		"[observer.example.com:65536]",
		"[observer.example.com:abc]",
		"[observer..example.com]",
		"[-observer.example.com]",
		"[observer_example.com]",
		"['[bad::host]:5970']",
		"['[observer.example.com]:5970']",
		"['2001:db8::10']",
	} {
		t.Run(invalid, func(t *testing.T) {
			corefixture.WriteFile(t, f.Config, string(base)+"readAllowedHosts: "+invalid+"\n")
			_, err := coreserver.LoadConfig(f.Config)
			require.ErrorContains(t, err, "readAllowedHosts")
		})
	}
}
