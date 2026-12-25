package transport

import (
	"reflect"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestStreamKeepAliveFitsTwoFramesInAProxysIdleTimer holds the interval to what
// it is chosen for, which the case table below cannot: it compares the constant
// with itself. The SDK reads zero as its own 30 seconds, which puts the second
// frame at the moment nginx gives up.
func TestStreamKeepAliveFitsTwoFramesInAProxysIdleTimer(t *testing.T) {
	const nginxProxyReadTimeout = 60 * time.Second
	if StreamKeepAlive < time.Second || 2*StreamKeepAlive >= nginxProxyReadTimeout {
		t.Errorf("StreamKeepAlive = %v, want at least a second and two of them inside %v", StreamKeepAlive, nginxProxyReadTimeout)
	}
}

// TestStreamableHTTPMapsFlags verifies the flag-to-SDK-options mapping:
// stateless defaults on (protocol 2026-07-28 requires it over HTTP), JSON
// response, the body cap and the idle-session timeout follow their flags, client
// aborts always propagate into handler contexts so in-flight mirror fetches are
// canceled, and the SDK's own DNS-rebinding check is always off because this
// server answers it itself. The keep-alive interval is this server's on every
// shape.
//
// The zero session timeout is a case of its own rather than a corner of the
// defaults row, because zero is what the SDK reads as "never close an idle
// session" — so a mapping that dropped the field would look exactly like a
// deployment that asked for no timeout.
func TestStreamableHTTPMapsFlags(t *testing.T) {
	const always = true // DisableLocalhostProtection and PropagateRequestCancellation
	tests := []struct {
		name string
		in   Options
		want mcp.StreamableHTTPOptions
	}{
		{"defaults", DefaultOptions(), mcp.StreamableHTTPOptions{Stateless: true, PropagateRequestCancellation: always, DisableLocalhostProtection: always}},
		{"stateful_opt_out", Options{Stateless: false}, mcp.StreamableHTTPOptions{Stateless: false, PropagateRequestCancellation: always, DisableLocalhostProtection: always}},
		{"json_response", Options{Stateless: true, JSONResponse: true}, mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, PropagateRequestCancellation: always, DisableLocalhostProtection: always}},
		{"body_limit", Options{Stateless: true, MaxRequestBodyBytes: 1024}, mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: 1024, PropagateRequestCancellation: always, DisableLocalhostProtection: always}},
		{"session_timeout", Options{SessionTimeout: 30 * time.Minute}, mcp.StreamableHTTPOptions{SessionTimeout: 30 * time.Minute, PropagateRequestCancellation: always, DisableLocalhostProtection: always}},
		{"no_session_timeout", Options{Stateless: false}, mcp.StreamableHTTPOptions{PropagateRequestCancellation: always, DisableLocalhostProtection: always}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// On every shape, and stated by this server: left at zero the SDK
			// would keep a POST's stream alive at an interval of its own.
			tt.want.StreamKeepAlive = StreamKeepAlive

			got := StreamableHTTP(tt.in)
			// DeepEqual, since the SDK's options carry a callback field and a
			// struct holding a func does not compare with ==.
			if !reflect.DeepEqual(*got, tt.want) {
				t.Errorf("StreamableHTTP(%+v) = %+v, want %+v", tt.in, *got, tt.want)
			}
		})
	}
}

// TestLocalhostProtectionIsOffOnEveryShape is the half of the pair that must not
// drift back, stated on its own rather than only inside the table above.
//
// The SDK refuses any non-loopback Host on a connection accepted on a loopback
// address, which is every reverse-proxy recipe this project documents, and it
// refuses it with plain text on a route a Streamable HTTP client reads as JSON.
// cmd/server's host guard answers the same question with the deployment's own
// flags in hand. Turning this back on would put the SDK's answer back in front
// of it, one layer further in, where no flag can reach it.
func TestLocalhostProtectionIsOffOnEveryShape(t *testing.T) {
	for name, opts := range map[string]Options{
		"the defaults":   DefaultOptions(),
		"the zero value": {},
		"every knob turned the other way": {
			Stateless: false, JSONResponse: true, MaxRequestBodyBytes: 1 << 20, ServesTLS: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if !StreamableHTTP(opts).DisableLocalhostProtection {
				t.Errorf("StreamableHTTP(%+v) left the SDK's localhost protection on", opts)
			}
		})
	}
}
