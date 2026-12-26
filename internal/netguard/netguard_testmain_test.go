package netguard

import (
	"os"
	"testing"

	"github.com/jmrplens/libgen-mcp/v2/internal/netguard/netguardtest"
)

// TestMain keeps this package's tests on this machine (see [netguardtest.Run]).
func TestMain(m *testing.M) {
	os.Exit(netguardtest.Run(m))
}
