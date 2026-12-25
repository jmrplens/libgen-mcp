package netguard_test

import (
	"os"
	"testing"

	"github.com/jmrplens/libgen-mcp/v2/internal/netguard/netguardtest"
)

// TestMain keeps this package's tests on this machine (see [netguardtest.Run]).
// It is in the external test package because netguardtest imports this one.
func TestMain(m *testing.M) {
	os.Exit(netguardtest.Run(m))
}
