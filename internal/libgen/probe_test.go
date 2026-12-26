package libgen

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmrplens/libgen-mcp/v2/internal/config"
	"github.com/jmrplens/libgen-mcp/v2/internal/mirrors"
)

// probeFixture reads a shared testdata file for the probe tests.
func probeFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// healthyProbeServer serves the search fixture on /index.php and the ads
// fixture on /ads.php, which is what a healthy mirror answers to a probe.
func healthyProbeServer(t *testing.T) *httptest.Server {
	t.Helper()
	search := probeFixture(t, "search_books.html")
	ads := probeFixture(t, "ads.html")
	mux := http.NewServeMux()
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(search)
	})
	mux.HandleFunc("/ads.php", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(ads)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestProbeMirrorHealthy verifies a mirror answering search and download routes
// is marked healthy and records both checks.
func TestProbeMirrorHealthy(t *testing.T) {
	srv := healthyProbeServer(t)
	c := newTestClient(staticMirrors{srv.URL})
	res := c.ProbeMirror(context.Background(), srv.URL)
	if !res.Healthy || !res.SearchOK || !res.DownloadChecked || !res.DownloadOK || res.Err != nil {
		t.Fatalf("ProbeMirror() = %+v, want healthy with both routes checked", res)
	}
	if res.Latency <= 0 {
		t.Error("Latency = 0, want the measured duration")
	}
	st := c.health.Status(srv.URL)
	if st.Health != mirrors.MirrorHealthy || st.LastProbe.IsZero() || st.LastError != "" {
		t.Errorf("health status = %+v, want healthy with probe time and no error", st)
	}
}

// TestProbeMirrorDownloadRouteFailure verifies a mirror that answers search but
// cannot serve the download route is unhealthy, not healthy.
func TestProbeMirrorDownloadRouteFailure(t *testing.T) {
	search := probeFixture(t, "search_books.html")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ads.php" {
			http.Error(w, "no key", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(search)
	}))
	defer srv.Close()
	c := newTestClient(staticMirrors{srv.URL})
	res := c.ProbeMirror(context.Background(), srv.URL)
	if res.Healthy {
		t.Fatalf("ProbeMirror() = %+v, want unhealthy when ads.php fails", res)
	}
	if !res.SearchOK || !res.DownloadChecked || res.DownloadOK || res.Err == nil || !strings.Contains(res.Err.Error(), "download route") {
		t.Errorf("ProbeMirror() = %+v, want search ok, download failed with route error", res)
	}
	if st := c.health.Status(srv.URL); st.Health != mirrors.MirrorUnhealthy {
		t.Errorf("health = %q, want unhealthy", st.Health)
	}
}

// TestProbeMirrorSearchFailures verifies a non-200 search or an unparseable page
// marks the mirror unhealthy.
func TestProbeMirrorSearchFailures(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"status 500": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "down", http.StatusInternalServerError)
		},
		"challenge page": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html><body>Just a moment...</body></html>"))
		},
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(handler)
			defer srv.Close()
			c := newTestClient(staticMirrors{srv.URL})
			res := c.ProbeMirror(context.Background(), srv.URL)
			if res.Healthy || res.SearchOK || res.DownloadChecked || res.Err == nil {
				t.Fatalf("ProbeMirror() = %+v, want unhealthy search failure", res)
			}
		})
	}
}

// TestGetPrefersHealthyMirrorAfterProbe verifies probe results reorder the
// candidates so a healthy mirror is tried before a dead preferred one.
func TestGetPrefersHealthyMirrorAfterProbe(t *testing.T) {
	var deadHits atomic.Int64
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		deadHits.Add(1)
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer dead.Close()
	good := healthyProbeServer(t)

	c := newTestClient(staticMirrors{dead.URL, good.URL})
	results := c.ProbeMirrors(context.Background())
	if len(results) != 2 {
		t.Fatalf("ProbeMirrors() returned %d results, want 2", len(results))
	}
	deadHits.Store(0)
	body, base, err := c.get(context.Background(), "/index.php", url.Values{"req": {"golang"}})
	if err != nil {
		t.Fatalf("get() error = %v", err)
	}
	if base != good.URL || !strings.Contains(string(body), "tablelibgen") {
		t.Errorf("get() served by %q, want the healthy mirror %q", base, good.URL)
	}
	if hits := deadHits.Load(); hits != 0 {
		t.Errorf("dead mirror got %d request(s) after being marked unhealthy, want 0", hits)
	}
}

// TestGetFailFastWhenAllMirrorsUnhealthy verifies that once every candidate is
// known unhealthy, a call tries one candidate and returns ErrAllMirrorsFailed
// instead of sweeping the list across retry passes.
func TestGetFailFastWhenAllMirrorsUnhealthy(t *testing.T) {
	var hits [2]atomic.Int64
	servers := make([]*httptest.Server, 2)
	for i := range servers {
		i := i
		servers[i] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits[i].Add(1)
			http.Error(w, "down", http.StatusBadGateway)
		}))
		defer servers[i].Close()
	}
	c := newTestClient(staticMirrors{servers[0].URL, servers[1].URL})
	c.retry = 5

	if results := c.ProbeMirrors(context.Background()); len(results) != 2 {
		t.Fatalf("ProbeMirrors() returned %d results, want 2", len(results))
	}
	if !c.health.AllUnhealthy([]string{servers[0].URL, servers[1].URL}) {
		t.Fatal("AllUnhealthy() = false after probing two dead mirrors")
	}
	hits[0].Store(0)
	hits[1].Store(0)

	_, _, err := c.get(context.Background(), "/index.php", url.Values{"req": {"golang"}})
	if !errors.Is(err, ErrAllMirrorsFailed) {
		t.Fatalf("get() error = %v, want ErrAllMirrorsFailed", err)
	}
	if total := hits[0].Load() + hits[1].Load(); total != 1 {
		t.Errorf("requests = %d, want 1 (one best candidate, one attempt)", total)
	}
}

// TestStartMirrorProbeProbesAndStops verifies the background probe runs against
// the candidates and stops when its context is canceled.
func TestStartMirrorProbeProbesAndStops(t *testing.T) {
	search := probeFixture(t, "search_books.html")
	ads := probeFixture(t, "ads.html")
	hit := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hit <- struct{}{}:
		default:
		}
		if r.URL.Path == "/ads.php" {
			_, _ = w.Write(ads)
			return
		}
		_, _ = w.Write(search)
	}))
	defer srv.Close()

	cfg := &config.Config{
		Timeout:                5 * time.Second,
		RateRPS:                1000,
		RateBurst:              100,
		RetryAttempts:          1,
		MaxConcurrentDownloads: 2,
		MirrorProbeInterval:    50 * time.Millisecond,
	}
	c := New(staticMirrors{srv.URL}, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	c.StartMirrorProbe(ctx)

	select {
	case <-hit:
	case <-time.After(3 * time.Second):
		t.Fatal("background probe never contacted the mirror")
	}
	cancel()
	c.Close()

	// Give the canceled loop a moment; after Close the probe must not keep
	// using a closed client or block. A second ProbeMirror still works.
	if res := c.ProbeMirror(context.Background(), srv.URL); !res.Healthy {
		t.Errorf("direct ProbeMirror after Close = %+v, want healthy", res)
	}
}
