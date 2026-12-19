package exporter

import (
	"fmt"
	"os"
	"testing"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestMain(m *testing.M) {
	if path := os.Getenv(fixtureCLIEnv); path != "" {
		if err := runMulticaFixture(path, os.Args[1:]); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	corefixture.Run(m)
}
