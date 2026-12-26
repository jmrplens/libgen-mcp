package discovery

import (
	"os"
	"testing"

	"github.com/jmrplens/libgen-mcp/v2/internal/netguard"
	"github.com/jmrplens/libgen-mcp/v2/internal/netguard/netguardtest"
)

// TestMain permits private destinations for this package's tests, and nothing
// off this machine (see [netguardtest.Run]).
//
// Every fixture here is served by an httptest server, which listens on loopback —
// the address family internal/netguard refuses, because a third party able to
// place a URL in an open-access index must not be able to aim this server at the
// operator's own network. Under the real policy these tests would spend their
// retry schedules failing to dial their own fixtures.
//
// Flipping it once per binary keeps the allowance out of the fifty-odd places a
// test builds a Config, and means a test added later inherits it rather than
// having to know the policy exists. The policy itself is exercised against real
// dials in internal/netguard.
func TestMain(m *testing.M) {
	restore := netguard.SetAllowPrivateForTest(true)
	code := netguardtest.Run(m)
	restore()
	os.Exit(code)
}
