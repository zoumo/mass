package browserfixture

import (
	"testing"

	"github.com/zoumo/mass/superagent/core/internal/corefixture"
)

func TestMain(m *testing.M) {
	corefixture.Run(m)
}
