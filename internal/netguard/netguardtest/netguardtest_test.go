package netguardtest

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jmrplens/libgen-mcp/v2/internal/netguard"
)

// tests is a suite [run] can run: one function and the code it ends with.
type tests func() int

// Run runs the suite.
func (f tests) Run() int { return f() }

// restoreAfter puts back what [run] replaces when the test ends. Run leaves its
// guard in place, and a test that calls run inside the binary's own Run would
// leave a second one, reporting to a buffer nobody reads, for the tests after it.
// Every request made here is waited for, so nothing is still reading either.
func restoreAfter(t *testing.T) {
	t.Helper()
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is a %T, want an *http.Transport", http.DefaultTransport)
	}
	resolver, proxy := net.DefaultResolver, transport.Proxy
	t.Cleanup(func() { net.DefaultResolver, transport.Proxy = resolver, proxy })
}

// get sends one GET through c and returns the error it ended with.
func get(t *testing.T, c *http.Client, rawURL string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		t.Fatalf("NewRequestWithContext(%q) error = %v", rawURL, err)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// TestRunFailsASuiteThatLeavesTheMachine verifies both halves of what makes the
// guard worth keeping: the request fails at once, whichever client sent it and
// however its host was written, and a suite whose every test passed anyway still
// ends in failure, naming the host.
func TestRunFailsASuiteThatLeavesTheMachine(t *testing.T) {
	guarded := func() *http.Client { return netguard.Client(0, true) }
	def := func() *http.Client { return http.DefaultClient }
	cases := []struct {
		name   string
		client func() *http.Client
		url    string
		want   string
	}{
		{name: "a name through a netguard client", client: guarded, url: "https://libgen.example.org/ads.php", want: "libgen.example.org"},
		{name: "a name through the default client", client: def, url: "https://libgen.example.org/ads.php", want: "libgen.example.org"},
		{name: "a public literal through a netguard client", client: guarded, url: "http://192.0.2.7/file", want: "192.0.2.7"},
		{name: "a public literal through the default client", client: def, url: "http://192.0.2.7/file", want: "192.0.2.7"},
		{name: "a private literal through a netguard client", client: guarded, url: "http://10.0.0.7/file", want: "10.0.0.7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restoreAfter(t)
			var report bytes.Buffer
			var err error
			started := time.Now()
			code := run(tests(func() int { err = get(t, tc.client(), tc.url); return 0 }), &report)

			if err == nil {
				t.Error("the request succeeded, want it refused")
			}
			if elapsed := time.Since(started); elapsed > 5*time.Second {
				t.Errorf("the refusal took %v, want it at once", elapsed)
			}
			if code != 1 {
				t.Errorf("exit code = %d, want 1 although every test passed", code)
			}
			if !strings.Contains(report.String(), "off this machine: "+tc.want) {
				t.Errorf("report = %q, want it to name %q", report.String(), tc.want)
			}
		})
	}
}

// TestRunLeavesALocalSuiteAlone verifies that fixtures are reached as before, by
// address and by name, and that the suite's own exit code is what comes back.
func TestRunLeavesALocalSuiteAlone(t *testing.T) {
	restoreAfter(t)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	byName := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)

	var report bytes.Buffer
	code := run(tests(func() int {
		for _, url := range []string{srv.URL, byName} {
			t.Run(url, func(t *testing.T) {
				if err := get(t, netguard.Client(0, true), url); err != nil {
					t.Errorf("a netguard client got %v, want the fixture reached", err)
				}
				if err := get(t, http.DefaultClient, url); err != nil {
					t.Errorf("http.DefaultClient got %v, want the fixture reached", err)
				}
			})
		}
		return 3
	}), &report)
	if code != 3 {
		t.Errorf("exit code = %d, want the suite's own 3", code)
	}
	if report.Len() != 0 {
		t.Errorf("report = %q, want nothing", report.String())
	}
}

// TestRunLeavesTheMetadataRuleToNetguard verifies that a metadata address is
// still refused by the policy under test and not by this guard, which would hide
// a policy that had stopped refusing it.
func TestRunLeavesTheMetadataRuleToNetguard(t *testing.T) {
	restoreAfter(t)
	var report bytes.Buffer
	var err error
	code := run(tests(func() int {
		err = get(t, netguard.Client(0, true), "http://169.254.169.254/latest/meta-data/")
		return 0
	}), &report)
	if !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Errorf("err = %v, want netguard.ErrBlockedAddress", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0: %s", code, report.String())
	}
}

// TestRunLeavesTheGuardInPlace verifies that nothing is written back once the
// suite is over. A connection a test gave up on may still be in the making then,
// and under the race detector that write failed a binary whose every test passed.
func TestRunLeavesTheGuardInPlace(t *testing.T) {
	restoreAfter(t)
	before := net.DefaultResolver
	var during *net.Resolver
	var report bytes.Buffer
	run(tests(func() int { during = net.DefaultResolver; return 0 }), &report)
	if during == before {
		t.Error("the resolver was not replaced while the suite ran")
	}
	if net.DefaultResolver != during {
		t.Error("the resolver was written again after the suite")
	}
	if err := get(t, http.DefaultClient, "http://192.0.2.7/file"); !errors.Is(err, ErrOffHost) {
		t.Errorf("a request after the suite got %v, want ErrOffHost", err)
	}
	if !strings.Contains(report.String(), "refused 192.0.2.7") {
		t.Errorf("report = %q, want this run's guard to have refused the request", report.String())
	}
}

// TestAnswerLookupsResolvesEveryName verifies the way out for a test whose
// subject resolves a name: it gets the address asked for, in either family, and
// the lookup is not reported.
func TestAnswerLookupsResolvesEveryName(t *testing.T) {
	for _, want := range []netip.Addr{Public, netip.MustParseAddr("2001:db8::1")} {
		t.Run(want.String(), func(t *testing.T) {
			restoreAfter(t)
			AnswerLookups(t, want)
			var report bytes.Buffer
			var got []netip.Addr
			var err error
			code := run(tests(func() int {
				got, err = net.DefaultResolver.LookupNetIP(t.Context(), "ip", "libgen.example.org")
				return 0
			}), &report)
			if err != nil || len(got) != 1 || got[0] != want {
				t.Errorf("LookupNetIP() = %v, %v, want [%v]", got, err, want)
			}
			if code != 0 {
				t.Errorf("exit code = %d, want 0: %s", code, report.String())
			}
		})
	}
}

// TestReplyRefusesWhatIsNotAQuery verifies that bytes that are not one DNS
// question are an error rather than an answer.
func TestReplyRefusesWhatIsNotAQuery(t *testing.T) {
	g := &guard{report: &bytes.Buffer{}}
	for name, query := range map[string][]byte{
		"truncated":   {0, 1, 2},
		"no question": make([]byte, 12),
	} {
		t.Run(name, func(t *testing.T) {
			if reply, err := g.reply(query); err == nil {
				t.Errorf("reply() = %v, want an error", reply)
			}
		})
	}
}

// TestMain runs this package's tests the way every other package that uses it
// does, so Run itself is exercised with a real testing.M.
func TestMain(m *testing.M) {
	os.Exit(Run(m))
}
