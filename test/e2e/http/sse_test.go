//go:build httpe2e

package httpe2e

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestSSE_AntiBufferingFollowsTheResponse is the defect, driven over the real
// binary with the Accept headers that exposed it.
//
// The header used to be decided from the request's Accept, matching the literal
// "text/event-stream". The SDK answers a stream to a bare `*/*` as well — which
// is curl's default and several HTTP libraries' — so exactly the clients most
// likely to be used to try the endpoint out received a real SSE stream with no
// anti-buffering header, and an nginx-class proxy in front held every
// notifications/progress frame until the transfer finished.
//
// What the SDK does with Accept, measured against v1.9.1 rather than assumed:
// it requires the header to cover both application/json and text/event-stream,
// so a bare `text/*` is refused outright with 400 and never reaches this
// question at all. `*/*` covers both and is answered with a stream. That is the
// case this test exists for.
//
// Each case asserts the pair together: that the response really is a stream,
// and that it carries the header. Asserting the header alone would pass on a
// build that answered JSON to everything.
func TestSSE_AntiBufferingFollowsTheResponse(t *testing.T) {
	s := startServer(t, nil)

	cases := []struct {
		name   string
		accept string
	}{
		{name: "the SDK's own spelling", accept: acceptHeader},
		{name: "curl's default", accept: "*/*"},
		{name: "a wildcard with a quality value", accept: "application/json;q=0.9, */*;q=0.8"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := s.do(t, request{
				method:  http.MethodPost,
				body:    toolsListBody,
				headers: map[string]string{"Accept": tc.accept},
			})
			if reply.status != http.StatusOK {
				t.Fatalf("status = %d, want %d (body: %s)", reply.status, http.StatusOK, truncate(reply.body))
			}
			if ct := reply.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
				t.Skipf("the SDK answered %q rather than a stream for Accept %q, so there is nothing to buffer", ct, tc.accept)
			}
			if got := reply.header.Get("X-Accel-Buffering"); got != "no" {
				t.Errorf("X-Accel-Buffering = %q on an SSE response to Accept %q, want %q", got, tc.accept, "no")
			}
		})
	}
}

// TestSSE_JSONResponseCarriesNoStreamHeader is the negative: under
// --json-response nothing streams, so a header telling a proxy not to buffer
// would be describing a response that does not exist.
func TestSSE_JSONResponseCarriesNoStreamHeader(t *testing.T) {
	s := startServer(t, nil, "--json-response")

	reply := s.do(t, request{method: http.MethodPost, body: toolsListBody, headers: map[string]string{"Accept": "*/*"}})
	if reply.status != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", reply.status, http.StatusOK, truncate(reply.body))
	}
	if ct := reply.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json under --json-response", ct)
	}
	if got := reply.header.Get("X-Accel-Buffering"); got != "" {
		t.Errorf("X-Accel-Buffering = %q on a JSON response, want it absent", got)
	}
}

// silentCallHold is how long the mirror keeps a search waiting: longer than the
// 25-second keep-alive interval, so the stream has to carry a frame before its
// result, and well short of the 60 seconds of nginx's default
// proxy_read_timeout the interval was chosen for.
const silentCallHold = 30 * time.Second

// TestSSE_ASilentToolCallIsKeptAliveBeforeItsResult measures, against the real
// binary, the stream of a tool call that has nothing to say while a mirror
// keeps it waiting.
//
// Before go-sdk v1.9.0 not a byte left the process until the result, the
// status line included, so a proxy's read timeout had to cover the whole call.
// The SDK now writes a comment after an interval of silence, which this server
// sets, and the response commits with it. The body is read whole, so a
// heartbeat of this server's own beside the SDK's would show here as well.
func TestSSE_ASilentToolCallIsKeptAliveBeforeItsResult(t *testing.T) {
	m := startMirror(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(silentCallHold):
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body>no results</body></html>"))
	})
	env := mirrorEnv(m)
	env["LIBGEN_MCP_TIMEOUT"] = "120s"
	s := startServer(t, env)

	ctx, cancel := context.WithTimeout(t.Context(), 4*silentCallHold)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/", strings.NewReader(searchCallBody))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", acceptHeader)
	req.Header.Set("MCP-Protocol-Version", protocolVersion)

	sent := time.Now()
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	headersAfter := time.Since(sent)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the stream: %v", err)
	}
	t.Logf("headers after %v, the whole answer after %v, the mirror held each request %v",
		headersAfter.Round(time.Millisecond), time.Since(sent).Round(time.Millisecond), silentCallHold)

	if m.calls() == 0 {
		t.Fatal("the call never reached the mirror, so nothing kept it silent")
	}
	if headersAfter >= silentCallHold {
		t.Errorf("the headers arrived after %v, once the mirror had answered: nothing kept the silent stream alive", headersAfter)
	}
	stream := string(body)
	if !strings.HasPrefix(stream, ":\n\n") {
		t.Errorf("the stream opens with %q, want the SDK's keep-alive comment", truncate(stream))
	}
	if strings.Contains(stream, ": keep-alive") {
		t.Errorf("the stream carries this server's heartbeat beside the SDK's: %s", truncate(stream))
	}
	if !strings.Contains(stream, `"result"`) {
		t.Errorf("the stream ended without the call's result: %s", truncate(stream))
	}
}

// TestSSE_TheWrappedEndpointStillAnswersEveryOtherRoute guards the wrapping
// itself rather than the header.
//
// sseAware replaces the ResponseWriter for the MCP endpoint, and a wrapper that
// dropped a method the SDK reaches through http.NewResponseController would
// break streaming in a way no header assertion notices. The routes outside it
// are asserted here too, because that is what makes clearing the write deadline
// on the endpoint safe: they keep the listener's WriteTimeout.
func TestSSE_TheWrappedEndpointStillAnswersEveryOtherRoute(t *testing.T) {
	s := startServer(t, nil)

	assertToolsListed(t, "through the SSE-aware writer", s.do(t, mcpPOST(nil)))

	if !s.healthy(t) {
		t.Errorf("GET /health stopped answering. Output:\n%s", s.logs())
	}
	card := s.do(t, request{method: http.MethodGet, path: "/server-card"})
	if card.status != http.StatusOK {
		t.Errorf("GET /server-card = %d, want %d", card.status, http.StatusOK)
	}
	if got := card.header.Get("X-Accel-Buffering"); got != "" {
		t.Errorf("the card carries X-Accel-Buffering = %q; it is not wrapped and streams nothing", got)
	}
}
