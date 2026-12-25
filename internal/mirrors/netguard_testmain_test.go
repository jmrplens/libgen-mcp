package mirrors

import (
	"os"
	"testing"

	"github.com/jmrplens/libgen-mcp/v2/internal/netguard/netguardtest"
)

// TestMain keeps this package's tests on this machine (see [netguardtest.Run]).
// A manager that is not pointed at a fixture asks the public catalog page, and
// one that is refused a private address looks up every mirror it knows.
func TestMain(m *testing.M) {
	os.Exit(netguardtest.Run(m))
}
