package prompts

import (
	"os"
	"testing"

	"github.com/jmrplens/libgen-mcp/v2/internal/netguard"
	"github.com/jmrplens/libgen-mcp/v2/internal/netguard/netguardtest"
)

// TestMain permits private destinations for this package's tests, and nothing
// off this machine (see [netguardtest.Run]).
//
// The fixtures here are served by httptest servers on loopback, which
// internal/netguard refuses by default so that a URL supplied by a third party
// cannot aim this server at the operator's own network. The policy itself is
// exercised against real dials in internal/netguard.
func TestMain(m *testing.M) {
	restore := netguard.SetAllowPrivateForTest(true)
	code := netguardtest.Run(m)
	restore()
	os.Exit(code)
}
