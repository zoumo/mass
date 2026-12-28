package browserfixture

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 5 && os.Args[1] == watchdogHostArg {
		if err := runWatchdogHost(os.Args[2], os.Args[3], os.Args[4]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			if errors.Is(err, errWatchdogHostEarlyExit) {
				os.Exit(23)
			}
			os.Exit(1)
		}
		os.Exit(0)
	}
	corefixture.Run(m)
}
