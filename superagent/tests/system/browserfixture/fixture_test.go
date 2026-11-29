package browserfixture

import (
	"testing"

	"github.com/zoumo/mass/superagent/internal/corefixture"
)

func TestMain(m *testing.M) {
	corefixture.Run(m)
}
