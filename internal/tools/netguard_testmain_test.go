package tools

import (
	"os"
	"testing"

	"github.com/jmrplens/libgen-mcp/v2/internal/libgen"
	"github.com/jmrplens/libgen-mcp/v2/internal/netguard"
	"github.com/jmrplens/libgen-mcp/v2/internal/netguard/netguardtest"
	"github.com/jmrplens/libgen-mcp/v2/internal/pathguard"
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
	// Caller-supplied local paths are refused until a deployment says otherwise,
	// and the tests here are a local deployment. Register sets this for real; the
	// many tests that call a read branch directly never reach it, and without this
	// they would all fail closed rather than exercise what they are about.
	//
	// It is only half of what a local path needs: the containment roots still
	// apply, so a test reading a fixture outside its own working directory names
	// that directory in the config it passes. See readTestCfg.
	pathguard.SetLocalAccess(true)
	// Registering the tools wires Anna's Archive in as the index asked after the
	// catalog. A test about that passes its handler a fixture; every other one
	// gets no mirrors rather than the real ones. It is not put back, because the
	// variable is a plain one and a goroutine a test left behind may still read it.
	libgen.SetAnnasMirrorsForTest(staticMirrors{})
	code := netguardtest.Run(m)
	restore()
	os.Exit(code)
}
