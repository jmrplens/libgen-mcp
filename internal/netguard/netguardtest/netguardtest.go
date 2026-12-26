package netguardtest

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// ErrOffHost is returned by a connection the guard refused because it was not to
// this machine.
var ErrOffHost = errors.New("a unit test tried to leave this machine")

// Run runs the package's tests with nothing but loopback in reach and returns
// the code to exit with, which is a failure when any test tried to go further,
// even if every test passed.
//
// Names are where a leak shows, because a real host is always written as one: the
// process's resolver is replaced by one that answers in memory, so no name is
// ever looked up and each one asked for is reported. An address written as a
// literal needs no lookup, so it is refused before the connection is made, for
// clients built by netguard and for http.DefaultClient. A proxy named by the
// environment is forgotten, because it would do both out of this process's sight.
//
// A client built by netguard is let through with a link-local cloud metadata
// address, to netguard's own rule, which always refuses it: that refusal is what
// some tests are about.
//
// A client that dials for itself, as a telemetry exporter does, is held to the
// names and not to the literals: give it a loopback address.
//
// The guard stays in place when Run returns, because the process is about to
// exit and the tests may have left connections being made: net/http finishes a
// dial that its request gave up on, and that goroutine reads what putting things
// back would write, which the race detector reports as a failure of the binary.
func Run(m *testing.M) int {
	return run(m, os.Stderr)
}

// runner is the part of testing.M that [Run] needs.
type runner interface{ Run() int }

// run is [Run] with the tests and the place to report given by the caller.
func run(m runner, report io.Writer) int {
	g := &guard{report: report}
	g.install()
	code := m.Run()
	if left := g.refused(); len(left) > 0 {
		_, _ = fmt.Fprintf(report, "FAIL: these tests asked for hosts off this machine: %s\n"+
			"Point the client at a fixture, or pin its source chain. Run with -v to see which test asks.\n",
			strings.Join(left, ", "))
		return max(code, 1)
	}
	return code
}

// answer is what the resolver says while [AnswerLookups] is in force.
var answer struct {
	sync.Mutex
	addr netip.Addr
}

// Public is an address reserved for documentation, so nobody has it, that
// netguard judges as it does any public one. It is for [AnswerLookups] in a test
// that needs its names to be somebody's and never connects to them.
var Public = netip.AddrFrom4([4]byte{192, 0, 2, 1})

// AnswerLookups makes every name resolve to addr until the test ends, for a test
// whose subject has to look one up. Those lookups are not reported. The answer is
// the whole process's, so the test cannot run in parallel with one it would
// mislead. It does nothing outside [Run].
func AnswerLookups(t *testing.T, addr netip.Addr) {
	t.Helper()
	set := func(a netip.Addr) (previous netip.Addr) {
		answer.Lock()
		defer answer.Unlock()
		previous, answer.addr = answer.addr, a
		return previous
	}
	previous := set(addr)
	t.Cleanup(func() { set(previous) })
}

// guard records what the tests of one binary asked for off this machine.
type guard struct {
	report io.Writer
	mu     sync.Mutex
	hosts  []string
}

// refuse records one destination, reports it every time so that -v places it
// under each test that asks, and returns the error the caller is to see.
func (g *guard) refuse(dest string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !slices.Contains(g.hosts, dest) {
		g.hosts = append(g.hosts, dest)
	}
	_, _ = fmt.Fprintf(g.report, "netguardtest: refused %s\n", dest)
	return fmt.Errorf("%w: %s", ErrOffHost, dest)
}

// refused returns every destination recorded so far.
func (g *guard) refused() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.hosts)
}

// proxyVariables are the ones [http.ProxyFromEnvironment] reads, which gRPC and
// the telemetry exporters ask as well as http.DefaultTransport.
var proxyVariables = []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"}

// install puts the guard in place, for good (see [Run]).
//
// The proxies go first: the environment is read once per process, by the first
// request, and no test has made one yet.
func (g *guard) install() {
	for _, name := range proxyVariables {
		_ = os.Unsetenv(name)
	}
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: g.dialResolver}
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t.Proxy = g.screen(t.Proxy)
		t.DialContext = g.screenDial(t.DialContext)
	}
}

// screen wraps the proxy function of a transport so that a request whose URL
// names an address off this machine is refused.
//
// The proxy function is the one part of http.DefaultTransport that is asked
// about every request and that netguard keeps when it clones the transport for a
// client of its own, so one hook covers both.
func (g *guard) screen(proxy func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		addr, err := netip.ParseAddr(req.URL.Hostname())
		if err == nil && !onHost(addr) && !slices.Contains(leftToNetguard, addr.Unmap()) {
			return nil, g.refuse(req.URL.Host)
		}
		if proxy == nil {
			return nil, nil // how http.Transport spells a direct connection
		}
		return proxy(req)
	}
}

// screenDial wraps the dialer of http.DefaultTransport so that it refuses every
// address off this machine, the ones [guard.screen] leaves to netguard included.
// A client of netguard's own replaces this dialer with one that applies its
// policy, so only a client with no policy to refuse them reaches this.
func (g *guard) screenDial(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if dest, err := netip.ParseAddrPort(address); err == nil && !onHost(dest.Addr()) {
			return nil, g.refuse(address)
		}
		return dial(ctx, network, address)
	}
}

// dialFunc is the type of http.Transport.DialContext.
type dialFunc = func(ctx context.Context, network, address string) (net.Conn, error)

// leftToNetguard are the link-local cloud metadata addresses, which netguard
// refuses under every policy (see [Run]). The ones that are not link-local are
// refused here like any other address.
var leftToNetguard = []netip.Addr{
	netip.AddrFrom4([4]byte{169, 254, 169, 254}),
	netip.AddrFrom4([4]byte{169, 254, 170, 2}),
}

// onHost reports whether a request to addr stays on this machine. The
// unspecified address is how a listener on every interface is dialed back.
func onHost(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsUnspecified()
}

// dialResolver stands in for the connection to a name server. The other end of
// it is served here, over the length-prefixed framing DNS uses on a stream,
// which is what the resolver speaks to a connection that is not a packet one.
func (g *guard) dialResolver(context.Context, string, string) (net.Conn, error) {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		for {
			var size [2]byte
			if _, err := io.ReadFull(server, size[:]); err != nil {
				return
			}
			query := make([]byte, binary.BigEndian.Uint16(size[:]))
			if _, err := io.ReadFull(server, query); err != nil {
				return
			}
			reply, err := g.reply(query)
			if err != nil {
				return
			}
			if _, err = server.Write(reply); err != nil {
				return
			}
		}
	}()
	return client, nil
}

// reply answers one DNS query, framed for a stream: the machine's own name with
// loopback, any other with what [AnswerLookups] set, and otherwise with "no such
// host" after recording the name.
func (g *guard) reply(query []byte) ([]byte, error) {
	var msg dnsmessage.Message
	if err := msg.Unpack(query); err != nil {
		return nil, fmt.Errorf("unpacking the query: %w", err)
	}
	if len(msg.Questions) != 1 {
		return nil, fmt.Errorf("%d questions in one query", len(msg.Questions))
	}
	question := msg.Questions[0]
	name := strings.TrimSuffix(question.Name.String(), ".")

	answer.Lock()
	addr := answer.addr
	answer.Unlock()
	// A resolver configured with a search domain asks for localhost under it.
	if name == "localhost" || strings.HasPrefix(name, "localhost.") {
		addr = netip.AddrFrom4([4]byte{127, 0, 0, 1})
	}

	response := dnsmessage.Message{
		ID: msg.ID, Response: true, RecursionDesired: msg.RecursionDesired, RecursionAvailable: true,
		Questions: msg.Questions,
	}
	if !addr.IsValid() {
		_ = g.refuse(name)
		response.RCode = dnsmessage.RCodeNameError
	} else if body := record(question.Type, addr); body != nil {
		response.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: question.Name, Type: question.Type, Class: question.Class, TTL: 1},
			Body:   body,
		}}
	}
	framed, err := response.AppendPack(make([]byte, 2))
	if err != nil {
		return nil, fmt.Errorf("packing the reply: %w", err)
	}
	binary.BigEndian.PutUint16(framed, uint16(len(framed)-2)) //nolint:gosec // one question and one record fit in a DNS message.
	return framed, nil
}

// record returns the record that answers a question of type t with addr, or nil
// when addr is of the other family.
func record(t dnsmessage.Type, addr netip.Addr) dnsmessage.ResourceBody {
	switch {
	case t == dnsmessage.TypeA && addr.Is4():
		return &dnsmessage.AResource{A: addr.As4()}
	case t == dnsmessage.TypeAAAA && addr.Is6():
		return &dnsmessage.AAAAResource{AAAA: addr.As16()}
	default:
		return nil
	}
}
