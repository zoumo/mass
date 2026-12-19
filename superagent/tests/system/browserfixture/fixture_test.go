package browserfixture

import (
	"testing"

	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestMain(m *testing.M) {
	corefixture.Run(m)
}
