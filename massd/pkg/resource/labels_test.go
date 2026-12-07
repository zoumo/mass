package resource_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestLabelsKubernetesSyntax(t *testing.T) {
	prefix := strings.Repeat(strings.Repeat("p", 63)+".", 3) + strings.Repeat("p", 61)
	name := strings.Repeat("A", 63)
	require.NoError(t, resource.ValidateLabels(map[string]string{
		"example.org/Some_Name-2.3": "",
		prefix + "/" + name:         name,
		"simple":                    "a_B-2.3",
	}))
	for _, labels := range []map[string]string{
		{"": "empty key"},
		{"/name": "empty prefix"},
		{"prefix/": "empty name"},
		{"prefix/name/extra": "extra segment"},
		{"Example.org/name": "invalid prefix"},
		{prefix + "p/" + name: "long prefix"},
		{name + "A": "long name"},
		{"name": name + "A"},
		{"name": "-leading"},
		{"name": "trailing."},
		{"name": "with space"},
	} {
		require.Error(t, resource.ValidateLabels(labels), "%v", labels)
	}
}
