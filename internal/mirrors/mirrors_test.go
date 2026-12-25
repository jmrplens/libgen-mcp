package mirrors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmrplens/libgen-mcp/v2/internal/config"
	"github.com/jmrplens/libgen-mcp/v2/internal/netguard"
	"github.com/jmrplens/libgen-mcp/v2/internal/netguard/netguardtest"
)

// errReader is an io.Reader that always fails, used to exercise the html.Parse
// error path in Parse.
type errReader struct{}

// Read always returns an error so html.Parse propagates a read failure.
func (errReader) Read([]byte) (int, error) { return 0, errors.New("read boom") }

// TestParseFixture verifies ParseFixture.
func TestParseFixture(t *testing.T) {
	f, err := os.Open("testdata/shadowlibraries.html")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := Parse(f)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	want := []string{"https://libgen.li", "https://libgen.vg", "https://libgen.la", "https://libgen.bz", "https://libgen.gl"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Parse() = %v, want %v", got, want)
	}
}

// TestParseNoMirrors verifies ParseNoMirrors.
func TestParseNoMirrors(t *testing.T) {
	if _, err := Parse(strings.NewReader("<html><body>nada</body></html>")); err == nil {
		t.Fatal("Parse() without mirrors should fail")
	}
}

// TestParseReadError verifies that Parse surfaces a reader failure instead of
// returning mirrors.
func TestParseReadError(t *testing.T) {
	if _, err := Parse(errReader{}); err == nil {
		t.Fatal("Parse() with a failing reader should error")
	}
}

// TestOrderPreferred verifies OrderPreferred.
func TestOrderPreferred(t *testing.T) {
	list := []string{"https://libgen.li", "https://libgen.vg"}
	got := orderPreferred(list, "https://libgen.vg")
	if got[0] != "https://libgen.vg" || len(got) != 2 {
		t.Errorf("orderPreferred() = %v", got)
	}
	// preferred absent from the list: it is prepended
	got = orderPreferred(list, "https://libgen.example")
	if got[0] != "https://libgen.example" || len(got) != 3 {
		t.Errorf("orderPreferred() with a new preferred = %v", got)
	}
}

// TestManagerFetchesAndCaches verifies ManagerFetchesAndCaches.
func TestManagerFetchesAndCaches(t *testing.T) {
	page, _ := os.ReadFile("testdata/shadowlibraries.html")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(page)
	}))
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "mirrors.json")
	m := &Manager{SourceURL: srv.URL, CachePath: cachePath, Preferred: "https://libgen.li", HTTP: srv.Client()}
	got := m.Mirrors(context.Background())
	if len(got) != 5 || got[0] != "https://libgen.li" {
		t.Fatalf("Mirrors() = %v", got)
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("cache not written: %v", err)
	}
}

// TestManagerUsesStaleCacheWhenSourceDown verifies that when discovery fails, an
// expired cache is used in preference to the hardcoded fallback: a list that was
// true yesterday beats one frozen at release time.
//
// The cache is deliberately given a host that is NOT in DefaultFallback, and
// Preferred is set to something else again. Both matter: Preferred is prepended
// unconditionally by orderPreferred, so asserting on got[0] proves nothing, and a
// cached host that also appears in the fallback cannot tell the two paths apart.
// The assertion is therefore on the tail, which only the cache can supply.
func TestManagerUsesStaleCacheWhenSourceDown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	const cached = "https://libgen.example-stale"
	for _, u := range DefaultFallback {
		if u == cached {
			t.Fatalf("test setup: %q is in DefaultFallback, so the cache path cannot be distinguished", cached)
		}
	}
	cachePath := filepath.Join(t.TempDir(), "mirrors.json")
	stale := cacheFile{FetchedAt: time.Now().Add(-48 * time.Hour), Mirrors: []string{cached}}
	data, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if werr := os.WriteFile(cachePath, data, 0o600); werr != nil {
		t.Fatal(werr)
	}
	m := &Manager{SourceURL: srv.URL, CachePath: cachePath, Preferred: "https://libgen.li", HTTP: srv.Client()}

	got := m.Mirrors(context.Background())
	want := []string{"https://libgen.li", cached}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Mirrors() with an expired cache = %v, want %v (the stale cache, not the fallback)", got, want)
	}
}

// TestManagerRediscoversAfterFallback checks that a transient fallback does not
// stay pinned in memory: if the first call falls back (source down), a second
// call with the source recovered returns the live-discovered list.
func TestManagerRediscoversAfterFallback(t *testing.T) {
	page, _ := os.ReadFile("testdata/shadowlibraries.html")
	var up bool // starts down
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Write(page)
	}))
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "mirrors.json")
	m := &Manager{SourceURL: srv.URL, CachePath: cachePath, Preferred: "https://libgen.li", HTTP: srv.Client()}

	// First call: source down, no cache -> hardcoded fallback.
	got := m.Mirrors(context.Background())
	if !reflect.DeepEqual(got, DefaultFallback) {
		t.Fatalf("first call = %v, want fallback %v", got, DefaultFallback)
	}
	if !m.cachedFromFallback {
		t.Fatalf("the fallback should be marked as cachedFromFallback")
	}

	// The source recovers; the second call must NOT reuse the pinned fallback.
	up = true
	got = m.Mirrors(context.Background())
	if len(got) != 5 || got[0] != "https://libgen.li" {
		t.Fatalf("second call after recovery = %v, want discovered list", got)
	}
	if m.cachedFromFallback {
		t.Fatalf("a live discovery should not be marked as fallback")
	}
}

// TestManagerRediscoversAfterTTL checks that, even after memoizing a live discovery,
// the in-memory result is refreshed once it exceeds cacheTTL (long-lived server).
func TestManagerRediscoversAfterTTL(t *testing.T) {
	page, _ := os.ReadFile("testdata/shadowlibraries.html")
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Write(page)
	}))
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "mirrors.json")
	m := &Manager{SourceURL: srv.URL, CachePath: cachePath, Preferred: "https://libgen.li", HTTP: srv.Client()}

	_ = m.Mirrors(context.Background())
	if hits != 1 {
		t.Fatalf("first call: hits = %d, want 1", hits)
	}
	// Within TTL: uses memory, no new fetch.
	_ = m.Mirrors(context.Background())
	if hits != 1 {
		t.Fatalf("within TTL: hits = %d, should not refetch", hits)
	}
	// Age the in-memory result and the disk cache beyond TTL (white-box).
	m.cachedAt = time.Now().Add(-2 * cacheTTL)
	stale := cacheFile{FetchedAt: time.Now().Add(-2 * cacheTTL), Mirrors: []string{"https://libgen.la"}}
	data, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(cachePath, data, 0o600)
	_ = m.Mirrors(context.Background())
	if hits != 2 {
		t.Fatalf("after TTL expiry: hits = %d, want re-discovery (2)", hits)
	}
}

// TestNewManager verifies the Manager constructor: the preferred mirror comes
// from the config when set, and defaults to DefaultPreferred when the config
// leaves it empty.
func TestNewManager(t *testing.T) {
	m, err := NewManager(&config.Config{Mirror: "https://libgen.la", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	if m.Preferred != "https://libgen.la" {
		t.Errorf("Preferred = %q, want the configured mirror", m.Preferred)
	}
	if m.SourceURL != DefaultSourceURL {
		t.Errorf("SourceURL = %q, want %q", m.SourceURL, DefaultSourceURL)
	}
	if m.CachePath == "" {
		t.Error("CachePath is empty, want a path under the OS cache dir")
	}

	def, err := NewManager(&config.Config{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	if def.Preferred != DefaultPreferred {
		t.Errorf("Preferred = %q, want DefaultPreferred %q", def.Preferred, DefaultPreferred)
	}
}

// TestManagerFallsBackToHardcoded verifies ManagerFallsBackToHardcoded.
func TestManagerFallsBackToHardcoded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	m := &Manager{SourceURL: srv.URL, CachePath: filepath.Join(t.TempDir(), "mirrors.json"), Preferred: "https://libgen.li", HTTP: srv.Client()}
	got := m.Mirrors(context.Background())
	if !reflect.DeepEqual(got, DefaultFallback) {
		t.Errorf("Mirrors() = %v, want fallback %v", got, DefaultFallback)
	}
}

// TestManagerUsesFreshCache verifies that a fresh (non-expired) disk cache is
// used directly, without hitting the network source.
func TestManagerUsesFreshCache(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()
	cachePath := filepath.Join(t.TempDir(), "mirrors.json")
	fresh := cacheFile{FetchedAt: time.Now(), Mirrors: []string{"https://libgen.bz", "https://libgen.gl"}}
	data, err := json.Marshal(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(cachePath, data, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	m := &Manager{SourceURL: srv.URL, CachePath: cachePath, Preferred: "https://libgen.bz", HTTP: srv.Client()}
	got := m.Mirrors(context.Background())
	if hits != 0 {
		t.Fatalf("a fresh cache should not trigger a fetch, hits = %d", hits)
	}
	if len(got) != 2 || got[0] != "https://libgen.bz" {
		t.Fatalf("Mirrors() = %v, want the cached list preferred-first", got)
	}
}

// TestFetchInvalidURL verifies that fetch fails when the source URL cannot be
// turned into a request (the http.NewRequestWithContext error path).
func TestFetchInvalidURL(t *testing.T) {
	m := &Manager{SourceURL: "http://invalid\x7fhost/", HTTP: http.DefaultClient}
	if _, err := m.fetch(context.Background()); err == nil {
		t.Fatal("fetch() with an invalid URL should error")
	}
}

// TestFetchConnectionError verifies that fetch surfaces a transport error when
// the source is unreachable (the HTTP.Do error path).
func TestFetchConnectionError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	client := srv.Client()
	srv.Close() // close before the request so the connection is refused
	m := &Manager{SourceURL: url, HTTP: client}
	if _, err := m.fetch(context.Background()); err == nil {
		t.Fatal("fetch() to a closed server should error")
	}
}

// TestReadCacheErrors covers the malformed and empty cache-file paths in readCache.
func TestReadCacheErrors(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"invalid-json", "{not valid json"},
		{"empty-mirrors", `{"fetched_at":"2020-01-01T00:00:00Z","mirrors":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mirrors.json")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			m := &Manager{CachePath: path}
			if _, err := m.readCache(); err == nil {
				t.Fatalf("readCache() with %s content should error", tc.name)
			}
		})
	}
}

// captureUnwritableCacheWarnings starts the once-per-process report afresh and
// returns a reader of the records logged until the test ends.
func captureUnwritableCacheWarnings(t *testing.T) func() []map[string]any {
	t.Helper()
	previousOnce := unwritableCacheOnce
	unwritableCacheOnce = &sync.Once{}
	var buf bytes.Buffer
	var mu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&lockedBuffer{mu: &mu, buf: &buf}, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		unwritableCacheOnce = previousOnce
	})
	return func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		var records []map[string]any
		for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("decoding %q: %v", line, err)
			}
			if record["msg"] == UnwritableCacheMessage {
				records = append(records, record)
			}
		}
		return records
	}
}

// lockedBuffer serializes writes to a buffer the test reads.
type lockedBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

// Write appends p under the lock.
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// TestWriteCacheMkdirError verifies that writeCache gives up (writing no file)
// when the cache directory cannot be created, and says so once, naming the
// directory: on a read-only root that is the only evidence that every start
// rediscovers the mirrors.
func TestWriteCacheMkdirError(t *testing.T) {
	records := captureUnwritableCacheWarnings(t)
	file := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The parent of the cache dir is a regular file, so MkdirAll cannot create it.
	cachePath := filepath.Join(file, "sub", "mirrors.json")
	m := &Manager{CachePath: cachePath}
	m.writeCache([]string{"https://libgen.li"})
	if _, err := os.Stat(cachePath); err == nil {
		t.Fatal("writeCache() should not create a file when MkdirAll fails")
	}

	got := records()
	if len(got) != 1 {
		t.Fatalf("got %d reports, want 1: %v", len(got), got)
	}
	if got[0]["level"] != "WARN" || got[0]["dir"] != filepath.Dir(cachePath) {
		t.Errorf("report = %v, want a WARN naming %s", got[0], filepath.Dir(cachePath))
	}
	if hint, _ := got[0]["hint"].(string); !strings.Contains(hint, "HOME") {
		t.Errorf("hint = %q, want it to say what moves the directory", hint)
	}
}

// TestWriteCacheWriteErrorIsReportedOncePerProcess covers the other failure,
// a directory that exists and a file that cannot be written into it, and the
// rule that keeps the report from repeating: both families, and every daily
// rewrite after them, fail the same way for the same reason.
func TestWriteCacheWriteErrorIsReportedOncePerProcess(t *testing.T) {
	records := captureUnwritableCacheWarnings(t)
	dir := t.TempDir()
	// A cache path that is itself a directory: MkdirAll of its parent
	// succeeds, and the write fails.
	// sequential: fixture setup, not a table of cases
	for _, name := range []string{"mirrors.json", "annas-mirrors.json"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	// sequential: the second and third writes are what the once is about
	for _, name := range []string{"mirrors.json", "annas-mirrors.json", "mirrors.json"} {
		m := &Manager{CachePath: filepath.Join(dir, name)}
		m.writeCache([]string{"https://libgen.li"})
	}

	if got := records(); len(got) != 1 {
		t.Errorf("got %d reports for three failed writes, want 1: %v", len(got), got)
	}
}

// TestWriteCacheThatSucceedsReportsNothing is the ordinary case.
func TestWriteCacheThatSucceedsReportsNothing(t *testing.T) {
	records := captureUnwritableCacheWarnings(t)
	m := &Manager{CachePath: filepath.Join(t.TempDir(), "cache", "mirrors.json")}
	m.writeCache([]string{"https://libgen.li"})
	if got := records(); len(got) != 0 {
		t.Errorf("a cache that was written was reported unwritable: %v", got)
	}
}

// TestWriteCacheMarshalError covers the marshal-error branch of writeCache.
// Marshaling a cacheFile cannot fail for runtime values, so the failure is
// injected through the jsonMarshal seam; writeCache must give up without
// writing a file.
func TestWriteCacheMarshalError(t *testing.T) {
	orig := jsonMarshal
	t.Cleanup(func() { jsonMarshal = orig })
	jsonMarshal = func(any) ([]byte, error) {
		return nil, errors.New("synthetic marshal failure")
	}
	cachePath := filepath.Join(t.TempDir(), "mirrors.json")
	m := &Manager{CachePath: cachePath}
	m.writeCache([]string{"https://libgen.li"})
	if _, err := os.Stat(cachePath); err == nil {
		t.Fatal("writeCache() should not create a file when marshaling fails")
	}
}

// TestNewManagerCacheDirError verifies that NewManager fails when the OS cache
// directory cannot be resolved.
func TestNewManagerCacheDirError(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if _, err := os.UserCacheDir(); err == nil {
		t.Skip("os.UserCacheDir still resolves a cache directory on this platform")
	}
	if _, err := NewManager(&config.Config{Timeout: time.Second}); err == nil {
		t.Fatal("NewManager() without a resolvable cache dir should fail")
	}
}

// TestParseFamilyAnnas verifies the Anna's Archive family extracts only
// annas-archive.<tld> hosts from a catalog page that also lists unrelated ones,
// deduplicating and preserving document order.
func TestParseFamilyAnnas(t *testing.T) {
	page := `<html><body>
		<a href="https://annas-archive.gl">gl</a>
		<a href="https://annas-archive.pk/">pk</a>
		<a href="https://libgen.li">not annas</a>
		<a href="https://annas-archive.gl">dup</a>
	</body></html>`

	got, err := ParseFamily(strings.NewReader(page), AnnasFamily)
	if err != nil {
		t.Fatalf("ParseFamily: %v", err)
	}
	want := []string{"https://annas-archive.gl", "https://annas-archive.pk"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseFamily() = %v, want %v", got, want)
	}
}

// TestParseFamilyLibgenUnchanged pins that generalizing the parser leaves the
// libgen family's behavior — and the exported Parse entry point — untouched.
func TestParseFamilyLibgenUnchanged(t *testing.T) {
	page := `<html><body><a href="https://libgen.li">li</a><a href="https://annas-archive.gl">no</a></body></html>`
	got, err := Parse(strings.NewReader(page))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if want := []string{"https://libgen.li"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Parse() = %v, want %v", got, want)
	}
}

// TestNewManagerForAnnasCachePath verifies the Anna's manager derives its own
// cache file, so the two families never overwrite each other's cached list, and
// takes its own preferred mirror.
func TestNewManagerForAnnasCachePath(t *testing.T) {
	m, err := NewManagerFor(AnnasFamily, &config.Config{Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewManagerFor: %v", err)
	}
	if base := filepath.Base(m.CachePath); base != "annas-mirrors.json" {
		t.Errorf("cache basename = %q, want annas-mirrors.json", base)
	}
	if m.Preferred != "https://annas-archive.gl" {
		t.Errorf("Preferred = %q, want https://annas-archive.gl", m.Preferred)
	}

	libgenMgr, err := NewManagerFor(LibgenFamily, &config.Config{Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewManagerFor(libgen): %v", err)
	}
	if libgenMgr.CachePath == m.CachePath {
		t.Errorf("both families share cache path %q", m.CachePath)
	}
}

// TestNewManagerForAnnasIgnoresConfiguredMirror verifies that LIBGEN_MIRROR (a
// libgen-family setting) does not hijack the Anna's family's preferred host.
func TestNewManagerForAnnasIgnoresConfiguredMirror(t *testing.T) {
	cfg := &config.Config{Timeout: time.Second, Mirror: "https://libgen.example"}
	m, err := NewManagerFor(AnnasFamily, cfg)
	if err != nil {
		t.Fatalf("NewManagerFor: %v", err)
	}
	if m.Preferred != "https://annas-archive.gl" {
		t.Errorf("Preferred = %q, want the Anna's default despite cfg.Mirror", m.Preferred)
	}
}

// TestAnnasFallbackUsedWithoutNetworkOrCache verifies a zero-network, zero-cache
// Anna's manager still yields the family's hardcoded mirrors rather than the
// libgen ones.
func TestAnnasFallbackUsedWithoutNetworkOrCache(t *testing.T) {
	m, err := NewManagerFor(AnnasFamily, &config.Config{Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewManagerFor: %v", err)
	}
	m.CachePath = filepath.Join(t.TempDir(), "absent.json")
	m.SourceURL = "http://127.0.0.1:0/unreachable"
	// Refusing that private address takes looking up every mirror the manager
	// names, to see whether one of them is private too.
	netguardtest.AnswerLookups(t, netguardtest.Public)

	got := m.Mirrors(context.Background())
	// got[0] is always m.Preferred, prepended by orderPreferred whatever the
	// discovery outcome, so it cannot show which family's fallback was used. The
	// whole list is compared instead: with the Anna's preferred host already first
	// in AnnasFamily.Fallback, the expected result is exactly that list, and a
	// manager that had resolved the libgen family would fail here.
	if !reflect.DeepEqual(got, AnnasFamily.Fallback) {
		t.Fatalf("Mirrors() = %v, want the Anna's fallback list %v", got, AnnasFamily.Fallback)
	}
	for _, u := range got {
		if strings.Contains(u, "libgen") {
			t.Errorf("Mirrors() returned the libgen mirror %q for an Anna's manager", u)
		}
	}
}

// TestOperatorHostsCoversConfigurationAndTheFamilyConstants pins what the
// destination guard is told this deployment chose for itself.
//
// The two halves are there for different reasons. LIBGEN_MIRROR and the Sci-Hub
// hosts are what an operator wrote down; the family constants are what this
// server picked on their behalf, which is the same kind of decision. A mirror
// hostname the catalog page lists is neither, and must not be here: the page is
// a third party, and one that started answering with 127.0.0.1 would otherwise
// be reading this server's own loopback back to it.
func TestOperatorHostsCoversConfigurationAndTheFamilyConstants(t *testing.T) {
	cfg := &config.Config{Mirror: "https://mirror.example.test", ScihubHosts: []string{"sci-hub.ee"}}
	got := OperatorHosts(cfg)

	for _, want := range []string{
		"https://mirror.example.test", "sci-hub.ee",
		DefaultSourceURL, DefaultPreferred, AnnasFamily.SourceURL, AnnasFamily.Preferred,
	} {
		t.Run(want, func(t *testing.T) {
			if !slices.Contains(got, want) {
				t.Errorf("OperatorHosts() = %v, missing %q", got, want)
			}
		})
	}
	for _, f := range KnownFamilies {
		for _, want := range f.Fallback {
			if !slices.Contains(got, want) {
				t.Errorf("OperatorHosts() = %v, missing the %s fallback %q", got, f.Name, want)
			}
		}
	}
	if slices.Contains(got, "https://libgen.example-scraped.test") {
		t.Error("OperatorHosts() carries a host nobody configured")
	}
	if len(OperatorHosts(nil)) == 0 {
		t.Error("OperatorHosts(nil) is empty; the family constants do not depend on a configuration")
	}
}

// TestManagerReachesTheMirrorTheOperatorConfigured is the wiring, asserted the
// way a deployment experiences it.
//
// A mirror on the operator's own network is an ordinary setup, and until the
// destination policy carried the operator-named set the only way to reach one
// was LIBGEN_MCP_ALLOW_PRIVATE_ADDRESSES — which opens every third-party URL in
// the same breath. The negative below is the half that has to keep working: the
// same private address, from a deployment that named nothing, stays refused.
func TestManagerReachesTheMirrorTheOperatorConfigured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	named, err := NewManagerFor(LibgenFamily, &config.Config{Mirror: srv.URL, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewManagerFor() error = %v", err)
	}
	resp, err := getThrough(t, named.HTTP, srv.URL)
	if err != nil {
		t.Fatalf("fetching the configured mirror failed: %v", err)
	}
	_ = resp.Body.Close()

	// Every mirror this one names is public, which the refusal looks up.
	netguardtest.AnswerLookups(t, netguardtest.Public)
	anonymous, err := NewManagerFor(LibgenFamily, &config.Config{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("NewManagerFor() error = %v", err)
	}
	resp, err = getThrough(t, anonymous.HTTP, srv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a private address nobody configured was reached")
	}
	if !errors.Is(err, netguard.ErrBlockedAddress) {
		t.Errorf("err = %v, want netguard.ErrBlockedAddress", err)
	}
}

// getThrough issues a context-carrying GET on the given client.
func getThrough(t *testing.T, c *http.Client, rawURL string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		t.Fatalf("NewRequestWithContext(%q) error = %v", rawURL, err)
	}
	return c.Do(req)
}
