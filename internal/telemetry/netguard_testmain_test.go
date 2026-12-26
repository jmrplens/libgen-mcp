package telemetry

import (
	"os"
	"testing"

	"github.com/jmrplens/libgen-mcp/v2/internal/netguard/netguardtest"
)

// TestMain keeps this package's tests on this machine (see [netguardtest.Run]):
// an exporter given an endpoint sends to it.
func TestMain(m *testing.M) {
	os.Exit(netguardtest.Run(m))
}
