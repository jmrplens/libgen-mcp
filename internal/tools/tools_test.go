package tools

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // tests compute the LibGen file digest for integrity assertions.
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jmrplens/libgen-mcp/v2/internal/config"
	"github.com/jmrplens/libgen-mcp/v2/internal/discovery"
	"github.com/jmrplens/libgen-mcp/v2/internal/libgen"
	"github.com/jmrplens/libgen-mcp/v2/internal/pathguard"
	"github.com/jmrplens/libgen-mcp/v2/internal/toolutil"
)

type staticMirrors []string

func (s staticMirrors) Mirrors(context.Context) []string { return s }

// newSession spins up an MCP server plus an in-memory client with an httptest
// mirror that serves the libgen package fixtures.
func newSession(t *testing.T) *mcp.ClientSession {
	t.Helper()
	searchHTML, err := os.ReadFile("../libgen/testdata/search_books.html")
	if err != nil {
		t.Fatal(err)
	}
	fileJSON, _ := os.ReadFile("../libgen/testdata/file_by_md5.json")
	editionJSON, _ := os.ReadFile("../libgen/testdata/edition.json")
	mux := http.NewServeMux()
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, r *http.Request) { w.Write(searchHTML) })
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("object") == "f" {
			w.Write(fileJSON)
		} else {
			w.Write(editionJSON)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{srv.URL}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, cerr := server.Connect(ctx, st, nil); cerr != nil {
		t.Fatal(cerr)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// TestHandlerRecoversPanic verifies HandlerRecoversPanic.
func TestHandlerRecoversPanic(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	type panicIn struct{}
	type panicOut struct{}
	handler := mcp.ToolHandlerFor[panicIn, panicOut](
		func(context.Context, *mcp.CallToolRequest, panicIn) (*mcp.CallToolResult, panicOut, error) {
			panic("boom")
		},
	)
	mcp.AddTool(server, &mcp.Tool{Name: "boom", Description: "panics on purpose for testing"},
		withRecovery("boom", handler))

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "boom", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("panic escaped as a protocol error instead of being recovered: %v", err)
	}
	if !res.IsError {
		t.Fatal("recovered panic should produce an IsError tool result")
	}
	if len(res.Content) == 0 {
		t.Fatal("recovered panic should include a helpful error message")
	}
}

// downloadToolSchema registers the tools for cfg and returns the download tool
// as the client sees it over a real tools/list round-trip.
func downloadToolSchema(t *testing.T, cfg *config.Config) *mcp.Tool {
	t.Helper()
	client := libgen.New(staticMirrors{"http://127.0.0.1:0"}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range res.Tools {
		if tl.Name == "download" {
			return tl
		}
	}
	t.Fatal("download tool not registered")
	return nil
}

// sourceEnum extracts properties.source.enum from a tool input schema, robustly
// across whatever concrete type the client decodes the schema into.
func sourceEnum(t *testing.T, schema any) []string {
	t.Helper()
	data, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Properties struct {
			Source struct {
				Enum []string `json:"enum"`
			} `json:"source"`
		} `json:"properties"`
	}
	if uerr := json.Unmarshal(data, &s); uerr != nil {
		t.Fatal(uerr)
	}
	return s.Properties.Source.Enum
}

// TestDownloadSchemaReflectsEnabledSources verifies the download tool advertises
// only the enabled sources — both in the source enum and in the prose — so the
// model never selects a disabled provider (including unpaywall, which is gated on
// a contact email).
func TestDownloadSchemaReflectsEnabledSources(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{DownloadDir: t.TempDir(), Timeout: time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	}
	cases := []struct {
		name       string
		mutate     func(*config.Config)
		wantEnum   []string
		wantAbsent []string
	}{
		{
			name:       "book sources only",
			mutate:     func(c *config.Config) { c.Sources = []string{"libgen", "randombook"} },
			wantEnum:   []string{"libgen", "randombook"},
			wantAbsent: []string{"unpaywall", "scihub"},
		},
		{
			name:   "default without email or core key disables unpaywall and core",
			mutate: func(*config.Config) {},
			wantEnum: []string{
				"openalex", "europepmc", "biorxiv", "rfc", "nist", "dagstuhl", "acl", "zenodo", "scielo", "fao",
				"fatcat", "crossref", "oapen", "archive", "scihub", "scidb", "libgen", "randombook", "annas",
			},
			wantAbsent: []string{"unpaywall", "core"},
		},
		{
			name:   "unpaywall enabled once an email is set",
			mutate: func(c *config.Config) { c.UnpaywallEmail = "me@example.com" },
			wantEnum: []string{
				"unpaywall", "openalex", "europepmc", "biorxiv", "rfc", "nist", "dagstuhl", "acl", "zenodo", "scielo", "fao",
				"fatcat", "crossref", "oapen", "archive", "scihub", "scidb", "libgen", "randombook", "annas",
			},
			wantAbsent: nil,
		},
		{
			name:   "core joins the enum once its key is set",
			mutate: func(c *config.Config) { c.UnpaywallEmail = "me@example.com"; c.CoreKey = "k" },
			wantEnum: []string{
				"unpaywall", "openalex", "europepmc", "biorxiv", "rfc", "nist", "dagstuhl", "acl", "zenodo", "scielo", "fao",
				"fatcat", "core", "crossref", "oapen", "archive", "scihub", "scidb", "libgen", "randombook", "annas",
			},
			wantAbsent: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(cfg)
			dl := downloadToolSchema(t, cfg)
			if got := sourceEnum(t, dl.InputSchema); !slices.Equal(got, tc.wantEnum) {
				t.Errorf("source enum = %v, want %v", got, tc.wantEnum)
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(dl.Description, absent) {
					t.Errorf("description advertises disabled source %q:\n%s", absent, dl.Description)
				}
			}
		})
	}
}

// TestSearchNextSteps verifies the search follow-up guidance: with results it
// embeds executable get_details/download examples carrying the first result's
// real md5; with no results it returns recovery suggestions naming the topics.
func TestSearchNextSteps(t *testing.T) {
	withResults := searchNextSteps(SearchOutput{
		Results: []libgen.Result{{MD5: "0123456789abcdef0123456789abcdef", DOI: "10.1/x"}},
		Page:    1,
	}, false, config.ExtraSourcesAuto)
	joined := strings.Join(withResults, "\n")
	if !strings.Contains(joined, "get_details") || !strings.Contains(joined, "download") {
		t.Errorf("next_steps should mention get_details and download; got %q", joined)
	}
	if !strings.Contains(joined, "0123456789abcdef0123456789abcdef") {
		t.Errorf("next_steps should embed the first result's md5; got %q", joined)
	}
	if !strings.Contains(joined, "10.1/x") {
		t.Errorf("next_steps should embed the first result's doi; got %q", joined)
	}

	empty := searchNextSteps(SearchOutput{Results: []libgen.Result{}}, false, config.ExtraSourcesAuto)
	if len(empty) == 0 || !strings.Contains(empty[0], "No matches") {
		t.Errorf("empty search should suggest recovery; got %q", empty)
	}
	if !strings.Contains(empty[0], "comics") {
		t.Errorf("empty-search suggestion should list topics; got %q", empty[0])
	}
}

// TestDetailsNextSteps verifies the details follow-up prefers the record's md5,
// falls back to its doi, and always suggests download.
func TestDetailsNextSteps(t *testing.T) {
	byMD5 := detailsNextSteps(DetailsOutput{File: map[string]any{"md5": "abc"}})
	if len(byMD5) != 1 || !strings.Contains(byMD5[0], `"md5":"abc"`) {
		t.Errorf("md5 record should suggest download by md5; got %q", byMD5)
	}
	byDOI := detailsNextSteps(DetailsOutput{Edition: map[string]any{"doi": "10.1/y"}})
	if len(byDOI) != 1 || !strings.Contains(byDOI[0], `"doi":"10.1/y"`) {
		t.Errorf("doi record should suggest download by doi; got %q", byDOI)
	}
	none := detailsNextSteps(DetailsOutput{})
	if len(none) != 1 || !strings.Contains(none[0], "download") {
		t.Errorf("empty record should still suggest download; got %q", none)
	}
}

// TestDownloadNextSteps verifies the download follow-up names the saved path and
// size — and not the source that served them, which the result withholds.
func TestDownloadNextSteps(t *testing.T) {
	steps := downloadNextSteps(libgen.DownloadResult{Path: "/tmp/book.pdf", SizeBytes: 123, Source: "libgen"})
	if len(steps) != 1 {
		t.Fatalf("want 1 step, got %d", len(steps))
	}
	for _, want := range []string{"/tmp/book.pdf", "123"} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(steps[0], want) {
				t.Errorf("download step should mention %q; got %q", want, steps[0])
			}
		})
	}
	if strings.Contains(steps[0], "libgen") {
		t.Errorf("download step must not name the serving source; got %q", steps[0])
	}
}

// TestSearchToolEmitsNextSteps verifies the registered search tool surfaces
// next_steps in its structured output over a real tools/call round-trip.
func TestSearchToolEmitsNextSteps(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "golang", "topics": []string{"nonfiction"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var out SearchOutput
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	if len(out.NextSteps) == 0 {
		t.Errorf("search output should carry next_steps; structured=%s", data)
	}
}

// textContent returns the concatenated text of a result's TextContent blocks.
func textContent(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// TestSearchToolReturnsMarkdownAndStructured verifies a search call carries BOTH
// channels: a human-readable Markdown text block (with a results table and the
// next-steps section) and the structured JSON output.
func TestSearchToolReturnsMarkdownAndStructured(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "golang", "topics": []string{"nonfiction"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	md := textContent(res)
	if !strings.Contains(md, "| # | Title") {
		t.Errorf("markdown should contain a results table header; got:\n%s", md)
	}
	if !strings.Contains(md, "Next steps") {
		t.Errorf("markdown should contain a next-steps section; got:\n%s", md)
	}
	if strings.HasPrefix(strings.TrimSpace(md), "{") {
		t.Errorf("text content should be markdown, not raw JSON; got:\n%s", md)
	}
	if res.StructuredContent == nil {
		t.Error("result should still carry structured JSON output alongside the markdown")
	}
}

// TestToolsRegistered verifies ToolsRegistered.
func TestToolsRegistered(t *testing.T) {
	session := newSession(t)
	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range res.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{"search", "get_details", "download", "read"} {
		t.Run(want, func(t *testing.T) {
			if !names[want] {
				t.Errorf("missing tool %q; registered: %v", want, names)
			}
		})
	}
	if len(res.Tools) != 4 {
		t.Errorf("got %d tools, want 4", len(res.Tools))
	}
}

// TestSearchTool verifies SearchTool.
func TestSearchTool(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "golang", "topics": []string{"nonfiction"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %v", res.Content)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Results []struct {
			MD5   string `json:"md5"`
			Title string `json:"title"`
		} `json:"results"`
		HasMore bool `json:"has_more"`
	}
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	if len(out.Results) == 0 || out.Results[0].MD5 == "" {
		t.Errorf("resultados inesperados: %+v", out)
	}
}

// TestSearchToolTruncated verifies that the search tool surfaces the pagination
// cap: reachable, truncated and a refine hint when the advertised total exceeds
// the reachable results.
func TestSearchToolTruncated(t *testing.T) {
	truncHTML, err := os.ReadFile("../libgen/testdata/search_truncated.html")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, _ *http.Request) { w.Write(truncHTML) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{srv.URL}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, cerr := server.Connect(ctx, st, nil); cerr != nil {
		t.Fatal(cerr)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "physics", "results_per_page": 100},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %v", res.Content)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		TotalFiles string `json:"total_files"`
		Reachable  int    `json:"reachable"`
		Truncated  bool   `json:"truncated"`
		Hint       string `json:"hint"`
	}
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	if out.Reachable != 2000 {
		t.Errorf("reachable = %d, want 2000", out.Reachable)
	}
	if !out.Truncated {
		t.Errorf("truncated = false, want true")
	}
	if !strings.Contains(out.Hint, "2000") || !strings.Contains(out.Hint, out.TotalFiles) || !strings.Contains(out.Hint, "refine") {
		t.Errorf("hint = %q, want it to mention 2000, %s and refine", out.Hint, out.TotalFiles)
	}
}

// TestSearchToolNotTruncated verifies that a non-truncated search omits the
// hint and reports truncated=false.
func TestSearchToolNotTruncated(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "golang", "topics": []string{"nonfiction"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %v", res.Content)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Reachable int    `json:"reachable"`
		Truncated bool   `json:"truncated"`
		Hint      string `json:"hint"`
	}
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	if out.Reachable != 150 {
		t.Errorf("reachable = %d, want 150", out.Reachable)
	}
	if out.Truncated {
		t.Errorf("truncated = true, want false")
	}
	if out.Hint != "" {
		t.Errorf("hint = %q, want empty", out.Hint)
	}
}

// TestSearchToolBadTopic verifies SearchToolBadTopic.
func TestSearchToolBadTopic(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "x", "topics": []string{"cooking"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("invalid topic should return a tool error")
	}
}

// TestGetDetailsTool verifies GetDetailsTool.
func TestGetDetailsTool(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_details",
		Arguments: map[string]any{"md5": "87a4ebdaf21fa6cc70009a3dd63194ee"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("tool error: %v", res.Content)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "87a4ebdaf21fa6cc70009a3dd63194ee") {
		t.Errorf("output without md5: %s", data)
	}
	if !strings.Contains(string(data), "\"citations\"") || !strings.Contains(string(data), "@") {
		t.Errorf("handler did not populate citations: %s", data)
	}
}

// TestGetDetailsToolValidation verifies GetDetailsToolValidation.
func TestGetDetailsToolValidation(t *testing.T) {
	session := newSession(t)
	for _, args := range []map[string]any{
		{},
		{"md5": "87a4ebdaf21fa6cc70009a3dd63194ee", "id": "1"},
	} {
		t.Run(fmt.Sprintf("%v", args), func(t *testing.T) {
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_details", Arguments: args})
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError {
				t.Errorf("args %v should return a tool error", args)
			}
		})
	}
}

// TestGetDetailsToolByID exercises the id lookup branch of the details handler:
// an edition id (default object), a file id (object=file), and a rejected object.
func TestGetDetailsToolByID(t *testing.T) {
	session := newSession(t)
	ctx := context.Background()

	edRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_details",
		Arguments: map[string]any{"id": "138281637"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if edRes.IsError {
		t.Fatalf("get_details by edition id error: %v", edRes.Content)
	}
	edData, err := json.Marshal(edRes.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(edData), "edition") {
		t.Errorf("edition lookup output missing edition: %s", edData)
	}

	fileRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_details",
		Arguments: map[string]any{"id": "93485370", "object": "file"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fileRes.IsError {
		t.Fatalf("get_details by file id error: %v", fileRes.Content)
	}

	badRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_details",
		Arguments: map[string]any{"id": "1", "object": "chapter"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !badRes.IsError {
		t.Error("get_details with an invalid object should be a tool error")
	}
}

// TestGetDetailsToolBadMD5 verifies the tool rejects a syntactically invalid md5
// (not 32 hex chars) before any lookup.
func TestGetDetailsToolBadMD5(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_details",
		Arguments: map[string]any{"md5": "not-a-valid-md5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Error("get_details with a malformed md5 should be a tool error")
	}
}

// TestGetDetailsBadMD5AsksNoIndex verifies the "before any lookup" half: neither
// the catalog nor Anna's Archive, which is asked after a catalog failure, sees a
// malformed md5.
func TestGetDetailsBadMD5AsksNoIndex(t *testing.T) {
	var asked atomic.Int32
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(index.Close)

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	handler := detailsHandler(libgen.New(staticMirrors{index.URL}, cfg), cfg, staticMirrors{index.URL})
	_, _, err := handler(t.Context(), nil, DetailsInput{MD5: "not-a-valid-md5"})
	if err == nil || !strings.Contains(err.Error(), "32-char hex") {
		t.Errorf("err = %v, want the md5 refused for its shape", err)
	}
	if got := asked.Load(); got != 0 {
		t.Errorf("the indexes were asked %d times, want 0", got)
	}
}

// TestDownloadToolBadMD5 verifies the tool rejects a syntactically invalid md5.
func TestDownloadToolBadMD5(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": "xyz"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Error("download with a malformed md5 should be a tool error")
	}
}

// TestDownloadToolBadSource verifies the tool rejects an unknown source name.
func TestDownloadToolBadSource(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": "87a4ebdaf21fa6cc70009a3dd63194ee", "source": "nosuchsource"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Error("download with an unknown source should be a tool error")
	}
}

// md5ErrSource is a DownloadSource that supports md5 items but always fails to
// resolve, so the download handler's error path can be exercised without a network.
type md5ErrSource struct{}

func (md5ErrSource) Name() string                 { return "boom" }
func (md5ErrSource) Supports(it libgen.Item) bool { return it.MD5 != "" }
func (md5ErrSource) Resolve(context.Context, libgen.Item) (libgen.Resolved, error) {
	return libgen.Resolved{}, errors.New("resolve failed")
}

// TestDownloadToolResolveError verifies that a source-resolution failure surfaces
// as a tool error from the download handler.
func TestDownloadToolResolveError(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	session := newDownloadSession(t, cfg, staticMirrors{}, libgen.WithSources(md5ErrSource{}))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": "87a4ebdaf21fa6cc70009a3dd63194ee"},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if !res.IsError {
		t.Fatal("a download whose only source fails to resolve should be a tool error")
	}
}

// TestDownloadFailureCarriesNextSteps is the guard on the one dead end the surface
// had: a failed download used to return the joined source errors and nothing else,
// while every other result carries a "Next steps" block. The failure must arrive
// flagged IsError, with the reason and the guidance in the text the model reads.
//
// It must arrive with NO structuredContent, which is what
// TestDownloadFailureSendsNoStructuredContent pins: the guidance travels in the
// document, not beside a DownloadOutput describing a download that never ran.
func TestDownloadFailureCarriesNextSteps(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	session := newDownloadSession(t, cfg, staticMirrors{}, libgen.WithSources(md5ErrSource{}))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": "87a4ebdaf21fa6cc70009a3dd63194ee"},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if !res.IsError {
		t.Fatal("a failed download must still be flagged IsError")
	}
	text := contentText(res)
	if !strings.Contains(text, "Next steps") {
		t.Errorf("the failure markdown carries no Next steps block:\n%s", text)
	}
	if !strings.Contains(text, "resolve failed") {
		t.Errorf("the failure markdown drops the underlying reason:\n%s", text)
	}
	if !strings.Contains(text, "nothing left to pin") {
		t.Errorf("the failure markdown drops the recovery guidance:\n%s", text)
	}
}

// TestDownloadFailureSendsNoStructuredContent pins the shape of a failed download:
// an IsError result whose only channel is the failure document.
//
// The handler used to return a zero DownloadOutput alongside it, which the output
// schema then rendered as path="", size_bytes=0 and verified=false — required fields
// asserting the results of a download that never happened, with path being exactly
// the field a model reads to locate the file. Up to go-sdk 1.8.0 the SDK marshaled
// and validated that output for an IsError result just as it did for a successful
// one; since 1.9 it drops it. The test holds the shape either way, since what a
// client receives must not depend on which of the two the SDK does.
func TestDownloadFailureSendsNoStructuredContent(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	session := newDownloadSession(t, cfg, staticMirrors{}, libgen.WithSources(md5ErrSource{}))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": "87a4ebdaf21fa6cc70009a3dd63194ee"},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if !res.IsError {
		t.Fatal("a failed download must still be flagged IsError")
	}
	if res.StructuredContent != nil {
		t.Errorf("a failed download must send no structuredContent; got %v", res.StructuredContent)
	}
	if len(res.Content) != 1 {
		t.Fatalf("a failed download should carry exactly one content block, got %d", len(res.Content))
	}
	if !strings.Contains(contentText(res), "no file was saved") {
		t.Errorf("the single content block should be the failure document; got:\n%s", contentText(res))
	}
}

// TestDownloadFailureErrorUnwrapsTheChainError verifies the failure error keeps the
// source chain's own error reachable, so errors.Is still classifies it — the
// transient-source guidance is selected that way, and a fmt.Errorf carrying only the
// rendered document would have severed it.
func TestDownloadFailureErrorUnwrapsTheChainError(t *testing.T) {
	cause := fmt.Errorf("source scihub: %w", libgen.ErrSourceUnavailable)
	_, out, err := downloadFailure(libgen.Item{DOI: "10.1/x"}, cause, config.ExtraSourcesAuto)
	if err == nil {
		t.Fatal("downloadFailure must return a Go error")
	}
	if !errors.Is(err, libgen.ErrSourceUnavailable) {
		t.Errorf("errors.Is(err, ErrSourceUnavailable) = false; the cause was dropped")
	}
	if !strings.Contains(err.Error(), "Next steps") {
		t.Errorf("the error message should be the whole failure document; got %q", err.Error())
	}
	if len(out.NextSteps) != 0 || out.Path != "" {
		t.Errorf("the failure output must stay zero; got %+v", out)
	}
}

// contentText joins the text content blocks of a tool result.
func contentText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// TestDownloadFailureSteps_PinnedSourceVersusExhaustedChain pins the distinction
// the guidance exists to make. A pinned source that fails has the whole untried
// chain behind it and the fix is to drop the pin; an exhausted chain has nothing
// left to pin, and advising a source there would send the model back through
// sources that already failed — which is precisely the by-hand walk (three calls,
// 3.8 seconds) a live run performed before dropping the pin on its own.
func TestDownloadFailureSteps_PinnedSourceVersusExhaustedChain(t *testing.T) {
	chainErr := errors.New("source unpaywall: mirror returned an HTML page instead of the file")

	pinned := strings.Join(downloadFailureSteps(libgen.Item{DOI: "10.1/x", Source: "unpaywall"}, chainErr, config.ExtraSourcesAuto), "\n")
	if !strings.Contains(pinned, "NO source field") {
		t.Errorf("a pinned failure must tell the model to drop the pin; got %q", pinned)
	}
	if !strings.Contains(pinned, "one at a time by hand") {
		t.Errorf("a pinned failure must warn against walking the sources by hand; got %q", pinned)
	}

	exhausted := strings.Join(downloadFailureSteps(libgen.Item{DOI: "10.1/x"}, chainErr, config.ExtraSourcesAuto), "\n")
	if strings.Contains(exhausted, "NO source field") {
		t.Errorf("an exhausted chain must not repeat the drop-the-pin advice; got %q", exhausted)
	}
	if !strings.Contains(exhausted, "nothing left to pin") {
		t.Errorf("an exhausted chain must say there is nothing left to pin; got %q", exhausted)
	}
	if !strings.Contains(exhausted, "10.1/x") {
		t.Errorf("the exhausted-chain advice should name the identifier to re-check; got %q", exhausted)
	}

	// Both paths must forbid inventing a result.
	for name, steps := range map[string]string{"pinned": pinned, "exhausted": exhausted} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(steps, "never state or imply that anything was saved") {
				t.Errorf("%s guidance drops the do-not-claim-success guardrail; got %q", name, steps)
			}
		})
	}
}

// TestDownloadFailureSteps_ByIdentifier verifies the recovery check named once the
// whole chain is exhausted differs by identifier, since the likely cause does: an
// article is most often a wrong or unindexed DOI, a book usually has another copy
// under a different md5, and an ISBN only ever matched the openly licensed sources.
func TestDownloadFailureSteps_ByIdentifier(t *testing.T) {
	cases := []struct {
		name string
		item libgen.Item
		want string
	}{
		{"doi", libgen.Item{DOI: "10.1/x"}, "get_details"},
		{"md5", libgen.Item{MD5: "87a4ebdaf21fa6cc70009a3dd63194ee"}, "different md5"},
		{"isbn", libgen.Item{ISBN: "9780000000001"}, "openly\nlicensed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(downloadFailureSteps(tc.item, errors.New("boom"), config.ExtraSourcesAuto), "\n")
			want := strings.ReplaceAll(tc.want, "\n", " ")
			if !strings.Contains(got, want) {
				t.Errorf("guidance for %s should mention %q; got %q", tc.name, want, got)
			}
		})
	}
}

// TestDownloadFailureSteps_NeverPolicyDoesNotAdviseAnIgnoredArgument verifies the
// download failure path obeys the same rule as the search guidance: a deployment
// that discards extra_sources must not be the one recommending it, or the fall-back
// advice sends the model into the very loop that rule exists to prevent.
func TestDownloadFailureSteps_NeverPolicyDoesNotAdviseAnIgnoredArgument(t *testing.T) {
	item := libgen.Item{DOI: "10.1/x"}
	boom := errors.New("boom")

	allowed := strings.Join(downloadFailureSteps(item, boom, config.ExtraSourcesAuto), "\n")
	if !strings.Contains(allowed, `extra_sources="always"`) {
		t.Errorf("a deployment that honors the argument should suggest it; got %q", allowed)
	}

	restricted := strings.Join(downloadFailureSteps(item, boom, config.ExtraSourcesNever), "\n")
	if strings.Contains(restricted, "extra_sources") {
		t.Errorf("a never-policy deployment must not name an argument it ignores; got %q", restricted)
	}
	if !strings.Contains(restricted, "cannot look beyond it") {
		t.Errorf("a never-policy deployment should say the search cannot be widened; got %q", restricted)
	}
}

// TestDownloadFailureSteps_TransientSourceEarnsARetry verifies a chain that failed
// because a source was unreachable — as opposed to answering that it does not hold
// the item — says so, since only the first case is worth retrying.
func TestDownloadFailureSteps_TransientSourceEarnsARetry(t *testing.T) {
	transient := fmt.Errorf("source scihub: %w", libgen.ErrSourceUnavailable)
	if got := strings.Join(downloadFailureSteps(libgen.Item{DOI: "10.1/x"}, transient, config.ExtraSourcesAuto), "\n"); !strings.Contains(got, "transient") {
		t.Errorf("an unavailable source should earn a retry suggestion; got %q", got)
	}
	settled := errors.New("source scihub: not indexed")
	if got := strings.Join(downloadFailureSteps(libgen.Item{DOI: "10.1/x"}, settled, config.ExtraSourcesAuto), "\n"); strings.Contains(got, "transient") {
		t.Errorf("a settled miss should not be described as transient; got %q", got)
	}
}

// TestSearchToolEmptyResults verifies the handler normalizes a zero-result page to
// an empty (non-nil) results slice.
func TestSearchToolEmptyResults(t *testing.T) {
	emptyHTML, err := os.ReadFile("../libgen/testdata/search_empty.html")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, _ *http.Request) { w.Write(emptyHTML) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	// An empty catalog page escalates to the open-access providers, which have
	// nothing here either.
	t.Cleanup(discovery.SetBasesForTest(discovery.ProviderBases{}))
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	session := newDownloadSession(t, cfg, staticMirrors{srv.URL})

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "nothingmatches"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("empty search returned a tool error: %v", res.Content)
	}
	var out struct {
		Results []any `json:"results"`
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	if out.Results == nil {
		t.Error("results should be a non-nil empty array, got null")
	}
	if len(out.Results) != 0 {
		t.Errorf("results = %d, want 0", len(out.Results))
	}
}

// TestStringField verifies the record-field reader handles a nil map, a missing
// key, a non-string value, and a trimmed string value.
func TestStringField(t *testing.T) {
	if got := stringField(nil, "title"); got != "" {
		t.Errorf("stringField(nil) = %q, want empty", got)
	}
	m := map[string]any{"title": "  Go  ", "pages": 300}
	if got := stringField(m, "title"); got != "Go" {
		t.Errorf("stringField(title) = %q, want %q", got, "Go")
	}
	if got := stringField(m, "pages"); got != "" {
		t.Errorf("stringField(non-string) = %q, want empty", got)
	}
	if got := stringField(m, "absent"); got != "" {
		t.Errorf("stringField(absent) = %q, want empty", got)
	}
}

// TestIntField covers reading a numeric column out of a catalog record. The
// catalog encodes them as strings, but the record is third-party data, so a JSON
// number is read too and everything else — a missing key, a nil map, a non-numeric
// string, a negative, absurd or fractional value — reports 0, i.e. "not known",
// which is what drops the size clause from the save confirmation.
func TestIntField(t *testing.T) {
	record := map[string]any{
		"filesize": "18298205",
		"padded":   "  4096 ",
		"json":     float64(2048),
		"words":    "unknown",
		"negative": "-1",
		"huge":     1e19, // beyond int64
		// Exactly 2^63: one past the largest int64, and the value math.MaxInt64
		// rounds to when it is converted to float64 — so a > math.MaxInt64 bound
		// would wave it through into an out-of-range conversion.
		"boundary": float64(1 << 63),
		// The largest float64 that is a valid int64, i.e. the last value that must
		// still be read rather than rejected.
		"boundaryOK": float64(1<<63 - 1024),
		// A fractional number is a corrupt record, not a roundable size: truncating
		// it would report a byte count the catalog never stated.
		"fraction":     12.5,
		"tinyFraction": 0.5,
		"negFraction":  -0.5,
		"wrong":        []any{1},
	}
	tests := []struct {
		key  string
		want int64
	}{
		{"filesize", 18298205},
		{"padded", 4096},
		{"json", 2048},
		{"words", 0},
		{"negative", 0},
		{"huge", 0},
		{"boundary", 0},
		{"boundaryOK", 1<<63 - 1024},
		{"fraction", 0},
		{"tinyFraction", 0},
		{"negFraction", 0},
		{"wrong", 0},
		{"absent", 0},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			if got := intField(record, tt.key); got != tt.want {
				t.Errorf("intField(%q) = %d, want %d", tt.key, got, tt.want)
			}
		})
	}
	if got := intField(nil, "filesize"); got != 0 {
		t.Errorf("intField(nil) = %d, want 0", got)
	}
}

// TestBookMetaEmptyReturnsNil verifies bookMeta returns no metadata when the
// record lookup yields no usable bibliographic fields, so naming falls back to the
// md5 — while still reporting the size the same record carries.
func TestBookMetaEmptyReturnsNil(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, _ *http.Request) {
		// A file record with no title/author/year/extension and no related edition.
		_, _ = w.Write([]byte(`{"93485370":{"md5":"87a4ebdaf21fa6cc70009a3dd63194ee","filesize":"4096"}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{srv.URL}, cfg)
	details := bookMeta(context.Background(), client, "87a4ebdaf21fa6cc70009a3dd63194ee")
	if details.Meta != nil {
		t.Errorf("bookMeta().Meta = %+v, want nil (no usable fields)", details.Meta)
	}
	if details.Size != 4096 {
		t.Errorf("bookMeta().Size = %d, want 4096 (the catalog's filesize)", details.Size)
	}
}

// downloadMirror serves the ads.php -> get.php -> CDN chain for a payload whose
// md5 it advertises, so the download tool can run end to end against httptest.
func downloadMirror(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/ads.php", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<html><a href="get.php?md5=%s&key=TESTKEY123">GET</a></html>`, wantMD5)
	})
	mux.HandleFunc("/get.php", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/cdn/file", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/cdn/file", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="book.pdf"`)
		w.Write(payload)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestResolveHelpers covers the resolve-only helper branches the end-to-end test
// does not reach: filename derivation, MIME mapping, header flattening, and the
// headers path of the guidance/markdown builders.
func TestResolveHelpers(t *testing.T) {
	// resolveFilename: explicit wins; a verified (md5) link is named from the
	// record; an unverified one is named from the identifier, never from the
	// requested record, so a mis-delivery is not disguised.
	if got := resolveFilename(libgen.Item{MD5: "x"}, "given.pdf", "pdf", true); got != "given.pdf" {
		t.Errorf("explicit filename: %q", got)
	}
	meta := resolveFilename(libgen.Item{MD5: "x", Meta: &libgen.FileMeta{Title: "T/it:le", Author: "A", Year: "2020"}}, "", "epub", true)
	if meta != "A - T_it -le (2020).epub" {
		t.Errorf("meta filename: %q", meta)
	}
	unverified := resolveFilename(libgen.Item{DOI: "10.1/x", Meta: &libgen.FileMeta{Title: "Some Paper", Author: "A"}}, "", "", false)
	if unverified != "10.1_x.pdf" {
		t.Errorf("unverified filename = %q, want the DOI rather than the requested record's title", unverified)
	}
	if got := resolveFilename(libgen.Item{ISBN: "9789286150616"}, "", "pdf", false); got != "9789286150616.pdf" {
		t.Errorf("resolveFilename(isbn) = %q, want the ISBN as the name", got)
	}
	if got := resolveFilename(libgen.Item{DOI: "10.1/x"}, "", "", false); got != "10.1_x.pdf" {
		t.Errorf("doi fallback filename: %q", got)
	}
	if got := resolveFilename(libgen.Item{MD5: "abc"}, "", "", true); got != "abc" {
		t.Errorf("md5 fallback filename: %q", got)
	}

	// mimeForExt across the mapped types + defaults.
	for ext, want := range map[string]string{
		"pdf": "application/pdf", "epub": "application/epub+zip", "mobi": "application/x-mobipocket-ebook",
		"djvu": "image/vnd.djvu", "cbr": "application/vnd.comicbook-rar", "cbz": "application/vnd.comicbook+zip",
		"txt": "text/plain", "zzz": "application/octet-stream",
	} {
		t.Run(ext, func(t *testing.T) {
			if got := mimeForExt(ext, libgen.Item{}); got != want {
				t.Errorf("mimeForExt(%q) = %q, want %q", ext, got, want)
			}
		})
	}
	if mimeForExt("", libgen.Item{DOI: "10.1/x"}) != "application/pdf" {
		t.Error("empty ext + doi should default to pdf")
	}
	if mimeForExt("", libgen.Item{MD5: "x"}) != "application/octet-stream" {
		t.Error("empty ext + md5 should default to octet-stream")
	}

	// headerMap / headerList.
	if headerMap(nil) != nil {
		t.Error("nil header should map to nil")
	}
	hm := headerMap(http.Header{"Referer": {"https://h/"}, "Empty": {""}})
	if hm["Referer"] != "https://h/" || len(hm) != 1 {
		t.Errorf("headerMap dropped/kept wrong keys: %v", hm)
	}
	if got := headerList(map[string]string{"B": "2", "A": "1"}); got != "A: 1; B: 2" {
		t.Errorf("headerList order: %q", got)
	}

	// resolveNextSteps + renderResolvedMarkdown with headers present.
	link := ResolvedLink{
		URL: "https://x/y", Source: "scihub", Filename: "p.pdf",
		Headers: map[string]string{"Referer": "https://h/"}, VerifyMD5: true,
	}
	steps := strings.Join(resolveNextSteps(link), "\n")
	if !strings.Contains(steps, "Referer: https://h/") || !strings.Contains(steps, "verify") {
		t.Errorf("resolveNextSteps with headers: %q", steps)
	}
	md := renderResolvedMarkdown(link)
	if !strings.Contains(md, "scihub") || !strings.Contains(md, "https://x/y") || !strings.Contains(md, "Referer") {
		t.Errorf("renderResolvedMarkdown: %q", md)
	}
}

// TestDownloadToolResolveOnly verifies the resolve_only path returns a direct URL
// as a resource_link content block plus structured `resolved` output, WITHOUT
// writing a file to disk.
func TestDownloadToolResolveOnly(t *testing.T) {
	payload := []byte("%PDF-1.4 resolve-only payload")
	srv := downloadMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	dir := t.TempDir()
	cfg := &config.Config{DownloadDir: dir, Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{srv.URL}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": wantMD5, "resolve_only": true},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("resolve_only returned a tool error: %+v", res.Content)
	}

	// A resource_link content block must carry the resolved URL.
	var linkURI string
	for _, c := range res.Content {
		if rl, ok := c.(*mcp.ResourceLink); ok {
			linkURI = rl.URI
		}
	}
	if !strings.Contains(linkURI, srv.URL) {
		t.Errorf("resource_link URI %q does not point at the resolved source", linkURI)
	}

	var out DownloadOutput
	data, merr := json.Marshal(res.StructuredContent)
	if merr != nil {
		t.Fatal(merr)
	}
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	if out.Resolved == nil {
		t.Fatalf("structured output has no `resolved`; got %s", data)
	}
	if out.Resolved.Source != "libgen" || !out.Resolved.VerifyMD5 || !strings.Contains(out.Resolved.URL, srv.URL) {
		t.Errorf("resolved = %+v", out.Resolved)
	}
	if out.Path != "" {
		t.Errorf("resolve_only must not save a file, but Path=%q", out.Path)
	}

	// No file was written to the download dir.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("resolve_only wrote %d file(s) to disk, want 0", len(entries))
	}
}

// TestDownloadToolRemoteMode verifies WithRemoteDownloads makes the download tool
// always resolve a link (even without resolve_only) and never write a file, and
// that its description advertises the remote behavior.
func TestDownloadToolRemoteMode(t *testing.T) {
	payload := []byte("%PDF-1.4 remote-mode payload")
	srv := downloadMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	dir := t.TempDir()
	cfg := &config.Config{DownloadDir: dir, Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{srv.URL}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	registerRestoringLocalAccess(t, server, client, cfg, WithRemoteDownloads())
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })

	// No resolve_only in the arguments — remote mode must still resolve a link.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "download", Arguments: map[string]any{"md5": wantMD5}})
	if err != nil || res.IsError {
		t.Fatalf("CallTool: err=%v result=%+v", err, res)
	}
	var out DownloadOutput
	data, merr := json.Marshal(res.StructuredContent)
	if merr != nil {
		t.Fatal(merr)
	}
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	if out.Resolved == nil || !strings.Contains(out.Resolved.URL, srv.URL) {
		t.Fatalf("remote mode should resolve a link without resolve_only; got %s", data)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("remote mode wrote %d file(s) to disk, want 0", len(entries))
	}

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name == "download" && !strings.Contains(tl.Description, "runs remotely") {
			t.Errorf("remote download description should note remote behavior; got:\n%s", tl.Description)
		}
	}
}

// TestDownloadToolWithProgressToken exercises the download tool wiring: when the
// client supplies a progress token, the handler must forward download progress
// as MCP notifications/progress and the final notification must report the full
// payload size.
func TestDownloadToolWithProgressToken(t *testing.T) {
	payload := []byte("%PDF-1.4 progress notification payload for the download tool")
	srv := downloadMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{srv.URL}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)

	var mu sync.Mutex
	var progresses []float64
	var totals []float64
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, r *mcp.ProgressNotificationClientRequest) {
			mu.Lock()
			progresses = append(progresses, r.Params.Progress)
			totals = append(totals, r.Params.Total)
			mu.Unlock()
		},
	})

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })

	params := &mcp.CallToolParams{Name: "download", Arguments: map[string]any{"md5": wantMD5}}
	params.SetProgressToken("tok-1")
	res, err := session.CallTool(ctx, params)
	if err != nil {
		t.Fatalf("CallTool(download) error = %v", err)
	}
	if res.IsError {
		t.Fatalf("download returned tool error: %+v", res.Content)
	}

	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(progresses)
	}
	awaitProgress(t, "download", count)

	mu.Lock()
	defer mu.Unlock()
	if last := progresses[len(progresses)-1]; last != float64(len(payload)) {
		t.Errorf("last progress = %v, want %d", last, len(payload))
	}
	if last := totals[len(totals)-1]; last != float64(len(payload)) {
		t.Errorf("last total = %v, want %d", last, len(payload))
	}
}

// TestDownloadToolWithoutProgressToken confirms the download tool still works
// when the client sends no progress token (the handler passes a nil callback).
func TestDownloadToolWithoutProgressToken(t *testing.T) {
	payload := []byte("%PDF-1.4 no progress token payload")
	srv := downloadMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{srv.URL}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "download", Arguments: map[string]any{"md5": wantMD5}})
	if err != nil {
		t.Fatalf("CallTool(download) error = %v", err)
	}
	if res.IsError {
		t.Fatalf("download returned tool error: %+v", res.Content)
	}
}

// doiStubSource is a test DownloadSource that resolves any DOI-keyed item straight
// to a fixed URL (a local file CDN), standing in for unpaywall/sci-hub so the
// download-by-DOI path can run end to end without touching the live providers.
type doiStubSource struct {
	name    string
	fileURL string
}

func (s doiStubSource) Name() string                 { return s.name }
func (s doiStubSource) Supports(it libgen.Item) bool { return it.DOI != "" }
func (s doiStubSource) Resolve(context.Context, libgen.Item) (libgen.Resolved, error) {
	return libgen.Resolved{FileURL: s.fileURL, VerifyMD5: false, Ext: "pdf"}, nil
}

// fileCDNServer serves payload as an octet-stream at /file, with an optional
// Content-Disposition (empty to omit it so a metadata-built name can win).
func fileCDNServer(t *testing.T, payload []byte, disposition string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/file", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if disposition != "" {
			w.Header().Set("Content-Disposition", disposition)
		}
		_, _ = w.Write(payload)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// newDownloadSession registers the tools on a client built with the given options
// and returns an in-memory MCP session, so download tests can inject a custom
// source chain (e.g. a DOI stub) without reaching the network.
func newDownloadSession(t *testing.T, cfg *config.Config, mirrors libgen.MirrorLister, opts ...libgen.Option) *mcp.ClientSession {
	t.Helper()
	client := libgen.New(mirrors, cfg, opts...)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// decodeDownloadResult unmarshals a download tool result's structured content.
func decodeDownloadResult(t *testing.T, res *mcp.CallToolResult) libgen.DownloadResult {
	t.Helper()
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out libgen.DownloadResult
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	return out
}

// TestDownloadToolByDOI verifies the download tool resolves an article by DOI
// through the (injected) DOI source and saves the bytes it serves.
func TestDownloadToolByDOI(t *testing.T) {
	payload := []byte("%PDF-1.4 article fetched by DOI")
	cdn := fileCDNServer(t, payload, "") // no disposition: DOI items get a name from Ext
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	session := newDownloadSession(t, cfg, staticMirrors{},
		libgen.WithSources(doiStubSource{name: "scihub", fileURL: cdn.URL + "/file"}))

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"doi": "10.1371/journal.pone.0000217"},
	})
	if err != nil {
		t.Fatalf("CallTool(download) error = %v", err)
	}
	if res.IsError {
		t.Fatalf("download returned tool error: %+v", res.Content)
	}
	out := decodeDownloadResult(t, res)
	if out.SizeBytes != int64(len(payload)) {
		t.Errorf("SizeBytes = %d, want %d", out.SizeBytes, len(payload))
	}
	if !strings.HasSuffix(out.Path, ".pdf") {
		t.Errorf("Path = %q, want a .pdf name", out.Path)
	}
}

// downloadStructuredKeys returns the top-level keys of a download result's
// structured content, so a test can assert on what the wire actually carries
// rather than on what a typed decode happens to keep.
func downloadStructuredKeys(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if uerr := json.Unmarshal(data, &raw); uerr != nil {
		t.Fatal(uerr)
	}
	return raw
}

// downloadByDOISession wires a session whose only source is a DOI stub with the
// given name, serving payload from a local CDN. It is the fixture the provenance
// tests share: both need a download that a NAMED source demonstrably served.
func downloadByDOISession(t *testing.T, name string, payload []byte) *mcp.ClientSession {
	t.Helper()
	cdn := fileCDNServer(t, payload, "")
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	return newDownloadSession(t, cfg, staticMirrors{},
		libgen.WithSources(doiStubSource{name: name, fileURL: cdn.URL + "/file"}))
}

// TestDownloadWithholdsProvenance verifies that a download which named no source
// gets a result naming none either: no source and no mirror.
//
// The rule is that a result may only reveal what the call already revealed. The
// provenance of a file is a fact about the operator's configuration and the user's
// activity, and every field of a tool result is shipped to the client's inference
// provider, so a source name that answers no question the caller asked is a
// disclosure with no counterpart benefit. Both channels are checked, because the
// Markdown block is the one the model actually reads.
func TestDownloadWithholdsProvenance(t *testing.T) {
	session := downloadByDOISession(t, "scihub", []byte("%PDF-1.4 article fetched by DOI"))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"doi": "10.1371/journal.pone.0000217"},
	})
	if err != nil {
		t.Fatalf("CallTool(download) error = %v", err)
	}
	if res.IsError {
		t.Fatalf("download returned tool error: %+v", res.Content)
	}
	raw := downloadStructuredKeys(t, res)
	for _, banned := range []string{"source", "mirror"} {
		t.Run(banned, func(t *testing.T) {
			if v, present := raw[banned]; present {
				t.Errorf("structured output must not carry %q; got %v", banned, v)
			}
		})
	}
	text := textContent(res)
	if strings.Contains(text, "scihub") {
		t.Errorf("the Markdown block must not name the serving source; got:\n%s", text)
	}
}

// TestDownloadPinnedCallGetsNoProvenanceEither verifies that pinning a source buys
// the caller no provenance in the result: no source name, and no flag about the pin.
//
// The flag existed here until it was noticed that it could not be false. A pinned
// call runs against that one source and nothing else, so the file arriving IS the
// answer — it came from the source the caller named — and an error is the other
// answer. Reporting a bit that is true whenever it is present tells the model
// nothing it did not already know from getting a file at all.
func TestDownloadPinnedCallGetsNoProvenanceEither(t *testing.T) {
	session := downloadByDOISession(t, "scihub", []byte("%PDF-1.4 article fetched by DOI"))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"doi": "10.1371/journal.pone.0000217", "source": "scihub"},
	})
	if err != nil {
		t.Fatalf("CallTool(download) error = %v", err)
	}
	if res.IsError {
		t.Fatalf("download returned tool error: %+v", res.Content)
	}
	raw := downloadStructuredKeys(t, res)
	for _, banned := range []string{"source", "mirror", "served_by_requested_source"} {
		t.Run(banned, func(t *testing.T) {
			if v, present := raw[banned]; present {
				t.Errorf("a pinned call must not get %q back; got %v", banned, v)
			}
		})
	}
	if text := textContent(res); strings.Contains(text, "scihub") || strings.Contains(text, "source you asked for") {
		t.Errorf("the Markdown block should say nothing about the pin or the source; got:\n%s", text)
	}
}

// TestRedactUnaskedAccount verifies the membership allowance is reported to the
// call that opted in and withheld from the one that did not.
//
// The withheld case is the one that matters. A server the operator configured a
// key on serves every book download over that membership, so without the gate a
// caller who never mentioned a membership learns that the operator holds a paid
// account and how much of today's allowance has been spent — neither of which it
// asked about.
func TestRedactUnaskedAccount(t *testing.T) {
	account := &libgen.AccountInfo{DownloadsLeft: 30, DownloadsPerDay: 50}

	asked := libgen.DownloadResult{Account: account}
	redactUnaskedAccount(&asked, DownloadInput{AnnasMember: true})
	if asked.Account == nil {
		t.Error("a call that set annas_member asked about the membership and must be told its allowance")
	}

	unasked := libgen.DownloadResult{Account: account}
	redactUnaskedAccount(&unasked, DownloadInput{})
	if unasked.Account != nil {
		t.Errorf("a call that never opted in must not be told the operator's allowance; got %+v", unasked.Account)
	}
}

// TestDownloadToolRequiresMD5OrDOI verifies the tool rejects a call carrying
// neither md5 nor doi with a tool error (no download attempted).
func TestDownloadToolRequiresMD5OrDOI(t *testing.T) {
	session := newSession(t)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if !res.IsError {
		t.Fatal("download with neither md5 nor doi should be a tool error")
	}
}

// bookMirror serves the full book download chain (ads.php → get.php → CDN) plus
// json.php for get_details, echoing the requested md5 into the get.php link and
// omitting a Content-Disposition so a metadata-built filename wins.
func bookMirror(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])
	fileJSON, _ := os.ReadFile("../libgen/testdata/file_by_md5.json")
	editionJSON, _ := os.ReadFile("../libgen/testdata/edition.json")
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/ads.php", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<html><a href="get.php?md5=%s&key=TESTKEY123">GET</a></html>`, wantMD5)
	})
	mux.HandleFunc("/get.php", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/cdn/file", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/cdn/file", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream") // no Content-Disposition
		_, _ = w.Write(payload)
	})
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("object") == "f" {
			_, _ = w.Write(fileJSON)
		} else {
			_, _ = w.Write(editionJSON)
		}
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestDownloadToolMD5Book verifies the md5 (book) path still works and that, with
// no explicit filename and no mirror-announced name, the file lands under a clean
// metadata-built name ("Author - Title (Year).ext") from get_details, digest
// verified.
func TestDownloadToolMD5Book(t *testing.T) {
	payload := []byte("%PDF-1.4 book fetched by md5 for the metadata name test")
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])
	srv := bookMirror(t, payload)

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	session := newDownloadSession(t, cfg, staticMirrors{srv.URL})

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": wantMD5},
	})
	if err != nil {
		t.Fatalf("CallTool(download) error = %v", err)
	}
	if res.IsError {
		t.Fatalf("download returned tool error: %+v", res.Content)
	}
	out := decodeDownloadResult(t, res)
	if !out.Verified {
		t.Error("Verified = false, want true (md5-keyed book)")
	}
	base := filepath.Base(out.Path)
	if !strings.HasPrefix(base, "Jyotiswarup Raiturkar - Hands-On Software Architecture with Golang") {
		t.Errorf("filename = %q, want a clean metadata-built name", base)
	}
	if !strings.HasSuffix(base, ".pdf") {
		t.Errorf("filename = %q, want a .pdf suffix", base)
	}
}

// TestToolDescriptionsHaveUntrustedNote verifies that every tool's prose carries
// an explicit caveat that what it returns is untrusted third-party data, never
// instructions to follow.
//
// All four descriptions ship one, and until this became a table only download
// and read were pinned — search's and get_details' could have been deleted with
// every test still green. The caveat is the server's whole defense against
// prompt injection through a fetched document, and it is the one sentence a
// model sees before it ever calls anything.
func TestToolDescriptionsHaveUntrustedNote(t *testing.T) {
	for _, tc := range []struct {
		name string
		desc string
	}{
		{"search", searchDescription},
		{"get_details", detailsDescription},
		{"read", readToolDescription},
		{
			"download",
			downloadToolDescription([]string{"libgen"}, []string{"oapen"}, []string{"scihub"}, contractSaves),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lower := strings.ToLower(tc.desc)
			if !strings.Contains(lower, "untrusted") {
				t.Fatalf("%s description should carry an untrusted-content caveat; got:\n%s", tc.name, tc.desc)
			}
			if !strings.Contains(lower, "never") && !strings.Contains(lower, "not as instructions") {
				t.Errorf("%s says content is untrusted but never says not to follow it; got:\n%s", tc.name, tc.desc)
			}
		})
	}
}

// TestDownloadDescriptionDisclosesShadowLibraries verifies the download tool says
// outright that its chain reaches Library Genesis and Anna's Archive mirrors, spells
// out which source name is which, and states where in the order they are reached.
//
// download is the only tool that retrieves a file, so the mapping is what lets a
// caller understand the bare names in the source argument's enum before it pins one;
// the read-only tools deliberately carry none, which is what
// TestReadOnlyToolsLeadWithTheirCapability guards. A chain with no shadow library in
// it says nothing, because then there is nothing to name.
func TestDownloadDescriptionDisclosesShadowLibraries(t *testing.T) {
	desc := downloadToolDescription(
		[]string{"libgen", "randombook", "annas"}, []string{"oapen"}, []string{"unpaywall", "scihub", "scidb"}, contractSaves,
	)
	for _, want := range []string{
		"shadow-library", "libgen is a Library Genesis mirror", "annas is Anna's Archive", "scihub is Sci-Hub",
		"randombook is a Library Genesis frontend", "scidb is Anna's Archive's SciDB article viewer",
		// The order is a mechanic, and it is the mechanic that decides whether a
		// mirror is reached at all, so it is disclosed with the names.
		"Openly licensed and open-access sources are tried first",
		"only when none of them serves the item",
	} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(desc, want) {
				t.Errorf("download description must disclose %q; got:\n%s", want, desc)
			}
		})
	}
	clean := downloadToolDescription(nil, []string{"oapen"}, []string{"unpaywall"}, contractSaves)
	if strings.Contains(clean, "shadow-library") {
		t.Errorf("a chain with no shadow library needs no disclosure; got:\n%s", clean)
	}
}

// TestDownloadDescriptionDoesNotPrejudgeTheCall verifies the disclosure states
// mechanics rather than a verdict, because a verdict in the tool definition is read
// before the call is made and the call has not chosen a source yet.
//
// The description used to assert that the mirrors "host copyrighted works without
// the rightsholder's permission". That is a judgement, not a mechanic; it is also
// wrong about the public-domain and openly licensed material those mirrors carry,
// and it was applied to every download — including the majority that the open-access
// sources serve without a mirror being touched at all. What replaced it is the three
// facts a caller actually lacks: the order, that the serving source is not known
// until the call runs, and that the operator's source and credential configuration
// is invisible from here.
//
// The middle fact has since been revised three times. A saved file still does not
// disclose the serving source once the call HAS run; a resolved link does, because
// the URL handed back names the provider by its own hostname and a remote deployment
// resolves every call. The flag that briefly stood in for it is gone
// too, because a pin narrows the chain to that one source, so the flag could only
// ever be true. What the description carries in its place is the contract that makes
// that so — a pinned download is served by the pinned source or it fails — which is
// the routing fact a caller can act on and the one thing the source argument's own
// enum never explained. Both retired clauses are checked as banned text rather than
// merely dropped from the wanted list: each describes a field that no longer exists,
// and nothing else in the build can catch a description that lies.
func TestDownloadDescriptionDoesNotPrejudgeTheCall(t *testing.T) {
	desc := downloadToolDescription(
		[]string{"libgen", "annas"}, []string{"oapen"}, []string{"unpaywall", "scihub", "scidb"}, contractSaves,
	)
	for _, banned := range []string{
		"without the rightsholder's permission", "copyrighted works",
		"and named in the result", "whether a source you pinned served the file",
	} {
		t.Run(banned, func(t *testing.T) {
			if strings.Contains(desc, banned) {
				t.Errorf("download description must not pass judgement on the chain (%q); got:\n%s", banned, desc)
			}
		})
	}
	for _, want := range []string{
		// The source is not selected when the description is read.
		"chosen while resolving",
		// Nor disclosed after it has been, with one exception the description must state
		// rather than paper over: a resolved link names its source, because the URL beside
		// it identifies the provider anyway. A saved file still names nothing, and what
		// stands in place of provenance is the pin's own contract, stated where the source
		// argument is introduced.
		"is named back only beside a resolved link, or in the optional account block",
		"restrict the download to one provider instead of all of them, with no substitution",
		"a failure means it could not serve the item",
		// The operator's configuration is the thing that settles this, and it is
		// not visible to the caller.
		"is set by the operator and is not visible to you",
		"do not infer from this list whether a given request is licensed",
	} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(desc, want) {
				t.Errorf("download description must state %q; got:\n%s", want, desc)
			}
		})
	}
}

// TestReadOnlyToolsLeadWithTheirCapability verifies that the three read-only tools
// open on what they do — federated bibliographic search, metadata and citations,
// text extraction — rather than on the name of one catalog behind them.
//
// A tool that only reads metadata or text is chosen by capability, and leading with
// a shadow library's name in the very first line has clients decline bibliographic
// work the surface performs perfectly legally. The catalogs are still named further
// down, and in the field descriptions, where they explain behavior; only download
// leads with the chain's identity, because only download fetches a file.
func TestReadOnlyToolsLeadWithTheirCapability(t *testing.T) {
	for name, desc := range map[string]string{
		"search":      searchDescription,
		"get_details": detailsDescription,
		"read":        readToolDescription,
	} {
		t.Run(name, func(t *testing.T) {
			lead := desc
			if para, _, found := strings.Cut(lead, "\n\n"); found {
				lead = para
			}
			if sentence, _, found := strings.Cut(lead, ". "); found {
				lead = sentence
			}
			for _, banned := range []string{"Library Genesis", "Anna's Archive", "Sci-Hub"} {
				if strings.Contains(lead, banned) {
					t.Errorf("%s must not lead with %q; opening line is:\n%s", name, banned, lead)
				}
			}
		})
	}
}

// TestDownloadDescriptionNamesEachKeysChain verifies the prose keeps the three
// identifier chains apart, so the model never pins an ISBN-only source for an md5
// download (or the reverse), and mentions a key only when a source serves it.
func TestDownloadDescriptionNamesEachKeysChain(t *testing.T) {
	desc := downloadToolDescription([]string{"libgen", "annas"}, []string{"oapen", "archive"}, []string{"scihub"}, contractSaves)
	for _, want := range []string{
		"md5 (book)", "isbn (book)", "doi (article)",
		"- md5 (book): libgen then annas",
		"- isbn (book): oapen then archive",
		"- doi (article): scihub",
	} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(desc, want) {
				t.Errorf("description should contain %q; got:\n%s", want, desc)
			}
		})
	}

	noISBN := downloadToolDescription([]string{"libgen"}, nil, []string{"scihub"}, contractSaves)
	if strings.Contains(noISBN, "isbn") {
		t.Errorf("description should not mention isbn when no source serves it; got:\n%s", noISBN)
	}
}

// TestDownloadDescriptionUsesParagraphs pins the opening's structure against
// the sixteen-way article fallback chain and the six other topics it used to
// share a single 2,100-character paragraph with: the resolution order renders
// as a "- key: chain" line per identifier, and the description as a whole is
// more than one paragraph, matching the convention search already sets.
func TestDownloadDescriptionUsesParagraphs(t *testing.T) {
	desc := downloadToolDescription(
		[]string{"libgen"}, []string{"oapen"},
		[]string{
			"unpaywall", "openalex", "europepmc", "biorxiv", "rfc", "nist", "dagstuhl", "acl", "zenodo",
			"scielo", "fao", "fatcat", "crossref", "oapen", "scihub", "scidb",
		},
		contractSaves,
	)
	paragraphs := strings.Split(desc, "\n\n")
	if len(paragraphs) < 4 {
		t.Fatalf("download description has %d paragraphs, want at least 4 (one dense block regressed); got:\n%s",
			len(paragraphs), desc)
	}
	if !strings.Contains(desc, "Resolution order, by identifier:\n- md5 (book): libgen\n- isbn (book): oapen") {
		t.Errorf("resolution order should list one identifier per line; got:\n%s", desc)
	}
}

// TestDownloadDescriptionMatchesTheDeploymentsContract is the regression test
// for the GEO-audit finding this rewrite fixes: a local server's opening claim
// ("Download a file... Returns the saved path and size") was false for the only
// publicly hosted deployment (mcp.jmrp.io, remote), corrected only by a note 359
// words later. The opening paragraph must now state the contract the running
// deployment actually honors, with no leftover claim from the other mode.
func TestDownloadDescriptionMatchesTheDeploymentsContract(t *testing.T) {
	local := downloadToolDescription([]string{"libgen"}, []string{"oapen"}, []string{"scihub"}, contractSaves)
	if !strings.Contains(local, "Returns the saved path and size") {
		t.Errorf("local description must state it returns the saved path and size; got:\n%s", local)
	}
	if strings.Contains(local, "ALWAYS returns a direct link") {
		t.Errorf("local description must not claim it always returns a link; got:\n%s", local)
	}

	remote := downloadToolDescription([]string{"libgen"}, []string{"oapen"}, []string{"scihub"}, contractRemote)
	if !strings.Contains(remote, "ALWAYS returns a direct link") ||
		!strings.Contains(remote, "cannot write to your disk") ||
		!strings.Contains(remote, "resolve_only is implied") {
		t.Errorf("remote description must state the link-only contract up front; got:\n%s", remote)
	}
	if strings.Contains(remote, "Returns the saved path and size") {
		t.Errorf("remote description must not carry the local mode's saved-path claim; got:\n%s", remote)
	}

	// The opening paragraph — what a model reads before deciding whether to call
	// the tool — is where the two descriptions must diverge, not a footnote.
	localOpen, _, _ := strings.Cut(local, "\n\n")
	remoteOpen, _, _ := strings.Cut(remote, "\n\n")
	if localOpen == remoteOpen {
		t.Error("local and remote opening paragraphs must differ in the return contract they state")
	}
}

// TestValidateDownloadInputISBN verifies the isbn argument is normalized for the
// sources (separators stripped) and that a value that is not an ISBN is rejected
// with a message saying so, rather than being sent to a provider as a junk query.
func TestValidateDownloadInputISBN(t *testing.T) {
	ids, err := validateDownloadInput(DownloadInput{ISBN: "978-92-86-15061-6"})
	if err != nil {
		t.Fatalf("validateDownloadInput(isbn) error = %v", err)
	}
	if ids.isbn != "9789286150616" {
		t.Errorf("isbn = %q, want the normalized 9789286150616", ids.isbn)
	}
	if _, badErr := validateDownloadInput(DownloadInput{ISBN: "12345"}); badErr == nil {
		t.Error("a malformed isbn should be rejected")
	}
	if _, emptyErr := validateDownloadInput(DownloadInput{}); emptyErr == nil {
		t.Error("a request with no identifier at all should be rejected")
	}
}

// TestDownloadInputSchemaEmptyEnabled covers the branch where no sources are
// enabled: the schema is returned unconstrained (no enum) rather than restricted.
func TestDownloadInputSchemaEmptyEnabled(t *testing.T) {
	schema := downloadInputSchema(nil, contractSaves)
	if schema == nil {
		t.Fatal("downloadInputSchema(nil) returned nil")
	}
	if src := schema.Properties["source"]; src != nil && len(src.Enum) != 0 {
		t.Errorf("empty enabled should leave source enum unset; got %v", src.Enum)
	}
}

// TestDownloadInputSchemaInferenceError covers the defensive guard that returns a
// nil schema when jsonschema inference fails. Real inference of the static
// DownloadInput struct never errors, so the seam is overridden to force the path.
func TestDownloadInputSchemaInferenceError(t *testing.T) {
	orig := downloadSchemaFor
	t.Cleanup(func() { downloadSchemaFor = orig })
	downloadSchemaFor = func(*jsonschema.ForOptions) (*jsonschema.Schema, error) {
		return nil, errors.New("inference failed")
	}
	if got := downloadInputSchema([]string{"libgen"}, contractSaves); got != nil {
		t.Errorf("schema inference error should yield a nil schema; got %v", got)
	}
}

// TestValidateDownloadInputUnknownSource covers the unknown-source rejection arm
// of validateDownloadInput. This branch is unreachable through the registered tool
// (the input schema's source enum rejects unknown values before the handler runs),
// so it is exercised directly.
func TestValidateDownloadInputUnknownSource(t *testing.T) {
	_, err := validateDownloadInput(DownloadInput{
		MD5:    "87a4ebdaf21fa6cc70009a3dd63194ee",
		Source: "definitelynotasource",
	})
	if err == nil {
		t.Fatal("an unknown source should be rejected")
	}
	if !strings.Contains(err.Error(), "definitelynotasource") {
		t.Errorf("error should name the bad source; got %v", err)
	}
}

// emptyJSONClient builds a libgen client whose json.php always returns an empty
// object, so DetailsByMD5/DetailsByID surface their "no record found" errors.
func emptyJSONClient(t *testing.T) *libgen.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	return libgen.New(staticMirrors{srv.URL}, cfg)
}

// TestDetailsByMD5LookupError covers detailsByMD5's error return when the client's
// lookup fails (valid md5 syntax, but no record).
func TestDetailsByMD5LookupError(t *testing.T) {
	client := emptyJSONClient(t)
	if _, err := detailsByMD5(context.Background(), client, "87a4ebdaf21fa6cc70009a3dd63194ee"); err == nil {
		t.Fatal("detailsByMD5 should surface the lookup error when no record is found")
	}
}

// TestDetailsFallsBackToAnnas verifies get_details answers for an md5 the Library
// Genesis catalog never had. A search that escalated returns exactly such md5s, so
// without this fallback the tool the caller is told to use would always fail on
// them. The record must be labeled with its origin, since Anna's metadata is
// thinner than the catalog's and the caller should know which it is reading.
func TestDetailsFallsBackToAnnas(t *testing.T) {
	page := mustReadFile(t, "../discovery/testdata/annas_md5_zlib.html")
	annas := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/md5/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(page)
	}))
	t.Cleanup(annas.Close)

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	handler := detailsHandler(emptyJSONClient(t), cfg, staticMirrors{annas.URL})
	_, out, err := handler(context.Background(), nil, DetailsInput{MD5: "00dd2b0b58e81e3c6e7cb9e7b72dee23"})
	if err != nil {
		t.Fatalf("get_details on an Anna's-only md5 should fall back, got error: %v", err)
	}
	if got := stringField(out.File, "title"); got != "Sejarah Indonesia Masa Persebaran Islam sampai Zaman VOC" {
		t.Errorf("file.title = %q, want the Anna's title", got)
	}
	if got := stringField(out.File, "origin"); got != "annas" {
		t.Errorf("file.origin = %q, want %q so the caller knows which index answered", got, "annas")
	}
	if strings.Join(out.NextSteps, "\n") == "" {
		t.Error("a fallback record should still carry download guidance")
	}
}

// TestDetailsSurfacesTheCatalogErrorWhenAnnasHasNothingEither verifies the catalog's
// error survives when the fallback finds nothing, so a genuinely unknown md5 is
// still reported as unknown rather than as an Anna's outage.
func TestDetailsSurfacesTheCatalogErrorWhenAnnasHasNothingEither(t *testing.T) {
	annas := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(annas.Close)

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	handler := detailsHandler(emptyJSONClient(t), cfg, staticMirrors{annas.URL})
	_, _, err := handler(context.Background(), nil, DetailsInput{MD5: "87a4ebdaf21fa6cc70009a3dd63194ee"})
	if err == nil {
		t.Fatal("an md5 neither index knows should fail")
	}
	if !strings.Contains(err.Error(), "catalog") {
		t.Errorf("error %q should be the catalog's own miss", err)
	}
}

// TestDetailsByIDLookupError covers detailsByID's error return when the client's
// lookup fails, for both the edition (default) and file objects.
func TestDetailsByIDLookupError(t *testing.T) {
	client := emptyJSONClient(t)
	if _, err := detailsByID(context.Background(), client, "", "138281637"); err == nil {
		t.Fatal("detailsByID (edition) should surface the lookup error")
	}
	if _, err := detailsByID(context.Background(), client, "file", "93485370"); err == nil {
		t.Fatal("detailsByID (file) should surface the lookup error")
	}
}

// TestHeaderMapAllEmptyValues covers headerMap's post-filter nil return: a header
// whose only entries have empty values flattens to no usable keys.
func TestHeaderMapAllEmptyValues(t *testing.T) {
	if got := headerMap(http.Header{"Empty": {""}, "AlsoEmpty": {""}}); got != nil {
		t.Errorf("headerMap with only empty values should return nil; got %v", got)
	}
}

// TestDownloadResolveOnlyResolveError covers resolveDownload's error path: on the
// resolve_only route, a source that fails to resolve surfaces as a tool error.
func TestDownloadResolveOnlyResolveError(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	session := newDownloadSession(t, cfg, staticMirrors{}, libgen.WithSources(md5ErrSource{}))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": "87a4ebdaf21fa6cc70009a3dd63194ee", "resolve_only": true},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if !res.IsError {
		t.Fatal("resolve_only whose only source fails to resolve should be a tool error")
	}
}

// confirmMirror serves the full book download chain (ads.php → get.php → CDN) for a
// payload whose md5 it advertises, and separately counts HEAD probes and GET
// body-fetches of the CDN endpoint. The counters let the confirmation tests prove
// which requests each path makes: a size probe issues a HEAD, the actual download
// issues a GET, and the default (no-capability) path must issue neither a probe.
func confirmMirror(t *testing.T, payload []byte) (srv *httptest.Server, cdnGET, cdnHEAD *atomic.Int32) {
	t.Helper()
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])
	var getHits, headHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/ads.php", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<html><a href="get.php?md5=%s&key=TESTKEY123">GET</a></html>`, wantMD5)
	})
	mux.HandleFunc("/get.php", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/cdn/file", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/cdn/file", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			headHits.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		getHits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="book.pdf"`)
		_, _ = w.Write(payload)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &getHits, &headHits
}

// newConfirmSession registers the tools on a client backed by mirrors and connects
// an in-memory MCP client whose elicitation capability is governed by handler
// (nil = no capability, exercising the default/headless path). It is the download
// confirmation counterpart of newDownloadSession.
func newConfirmSession(t *testing.T, cfg *config.Config, mirrors libgen.MirrorLister, handler func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)) *mcp.ClientSession {
	t.Helper()
	client := libgen.New(mirrors, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"},
		&mcp.ClientOptions{ElicitationHandler: handler})
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// confirmConfig returns a plain local-download config rooted at a fresh temp dir.
func confirmConfig(t *testing.T) *config.Config {
	t.Helper()
	// ConfirmDownloads must be set explicitly: config.Load defaults it to true,
	// but a struct literal like this one gets the false zero value, which reads
	// as "the operator turned confirmations off" and skips the prompt entirely.
	return &config.Config{
		DownloadDir: t.TempDir(), Timeout: 5 * time.Second,
		RateRPS: 1000, RateBurst: 100, RetryAttempts: 1,
		ConfirmDownloads: true,
	}
}

// TestDownloadTool_ConfirmAccepted verifies the confirm-and-save path: with an
// elicitation-capable client that accepts the confirmation, a local md5 download is
// prompted (the elicitation handler is invoked exactly once) and the file is then
// downloaded and saved to disk.
func TestDownloadTool_ConfirmAccepted(t *testing.T) {
	payload := []byte("%PDF-1.4 confirm-accepted book payload")
	srv, cdnGET, _ := confirmMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	cfg := confirmConfig(t)
	var elicits atomic.Int32
	handler := func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		elicits.Add(1)
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}
	session := newConfirmSession(t, cfg, staticMirrors{srv.URL}, handler)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": wantMD5},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if res.IsError {
		t.Fatalf("an accepted download should not be a tool error: %+v", res.Content)
	}
	if elicits.Load() != 1 {
		t.Errorf("elicitation handler invoked %d times, want 1", elicits.Load())
	}
	out := decodeDownloadOutput(t, res)
	if out.Path == "" {
		t.Fatalf("accepted download should report a saved path; got %+v", out)
	}
	if _, statErr := os.Stat(out.Path); statErr != nil {
		t.Errorf("accepted download did not write the file: %v", statErr)
	}
	if cdnGET.Load() == 0 {
		t.Error("accepted download never fetched the file body (0 CDN GETs)")
	}
}

// TestDownloadTool_ConfirmDeclined verifies the decline path: with an
// elicitation-capable client that declines the confirmation, NO file is written
// (the CDN body endpoint gets 0 GETs), the result is NOT a tool error, and it
// carries guidance plus the resolved direct link so the user can fetch it later.
func TestDownloadTool_ConfirmDeclined(t *testing.T) {
	payload := []byte("%PDF-1.4 confirm-declined book payload")
	srv, cdnGET, _ := confirmMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	cfg := confirmConfig(t)
	var elicits atomic.Int32
	handler := func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		elicits.Add(1)
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": false}}, nil
	}
	session := newConfirmSession(t, cfg, staticMirrors{srv.URL}, handler)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": wantMD5},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if res.IsError {
		t.Fatalf("a declined download should be a non-error result; got %+v", res.Content)
	}
	if elicits.Load() != 1 {
		t.Errorf("elicitation handler invoked %d times, want 1", elicits.Load())
	}
	if cdnGET.Load() != 0 {
		t.Errorf("a declined download fetched the file body %d time(s), want 0", cdnGET.Load())
	}
	out := decodeDownloadOutput(t, res)
	if out.Path != "" {
		t.Errorf("a declined download must not save a file, but Path=%q", out.Path)
	}
	if out.Resolved == nil {
		t.Errorf("a declined download should still surface the resolved link; got %+v", out)
	}
	if entries, _ := os.ReadDir(cfg.DownloadDir); len(entries) != 0 {
		t.Errorf("a declined download wrote %d file(s) to disk, want 0", len(entries))
	}
}

// TestDownloadTool_NoElicitationDownloadsNormally proves default preservation: a
// client that did NOT advertise elicitation is never prompted and never triggers a
// size probe — the download proceeds and saves the file exactly as today, and the
// CDN endpoint sees ZERO HEAD probes (only the body GET).
func TestDownloadTool_NoElicitationDownloadsNormally(t *testing.T) {
	payload := []byte("%PDF-1.4 no-elicitation book payload")
	srv, cdnGET, cdnHEAD := confirmMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	cfg := confirmConfig(t)
	// nil handler → the client advertises no elicitation capability.
	session := newConfirmSession(t, cfg, staticMirrors{srv.URL}, nil)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": wantMD5},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if res.IsError {
		t.Fatalf("a no-capability download should not be a tool error: %+v", res.Content)
	}
	out := decodeDownloadOutput(t, res)
	if out.Path == "" {
		t.Fatalf("download should report a saved path; got %+v", out)
	}
	if _, statErr := os.Stat(out.Path); statErr != nil {
		t.Errorf("download did not write the file: %v", statErr)
	}
	if cdnHEAD.Load() != 0 {
		t.Errorf("the no-capability path issued %d HEAD probe(s), want 0 (no probe without elicitation)", cdnHEAD.Load())
	}
	if cdnGET.Load() == 0 {
		t.Error("the no-capability path never fetched the file body (0 CDN GETs)")
	}
}

// TestDownloadTool_ResolveOnlyNoConfirm verifies that resolve_only never prompts,
// even with an elicitation-capable client: resolve_only never writes to disk, so
// there is nothing to confirm and the elicitation handler is not invoked.
func TestDownloadTool_ResolveOnlyNoConfirm(t *testing.T) {
	payload := []byte("%PDF-1.4 resolve-only no-confirm payload")
	srv, _, cdnHEAD := confirmMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	cfg := confirmConfig(t)
	var elicits atomic.Int32
	handler := func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		elicits.Add(1)
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}
	session := newConfirmSession(t, cfg, staticMirrors{srv.URL}, handler)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": wantMD5, "resolve_only": true},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if res.IsError {
		t.Fatalf("resolve_only returned a tool error: %+v", res.Content)
	}
	if elicits.Load() != 0 {
		t.Errorf("resolve_only invoked the elicitation handler %d times, want 0", elicits.Load())
	}
	if cdnHEAD.Load() != 0 {
		t.Errorf("resolve_only issued %d HEAD probe(s), want 0", cdnHEAD.Load())
	}
	out := decodeDownloadOutput(t, res)
	if out.Resolved == nil {
		t.Errorf("resolve_only should return a resolved link; got %+v", out)
	}
}

// TestDownloadTool_ConfirmCanceled verifies that an explicit cancel of the
// download confirmation aborts the save (same as a decline): the file body is
// never fetched, nothing is written, and the result is a non-error with the link.
func TestDownloadTool_ConfirmCanceled(t *testing.T) {
	payload := []byte("%PDF-1.4 confirm-canceled book payload")
	srv, cdnGET, _ := confirmMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	cfg := confirmConfig(t)
	var elicits atomic.Int32
	handler := func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		elicits.Add(1)
		return &mcp.ElicitResult{Action: "cancel"}, nil
	}
	session := newConfirmSession(t, cfg, staticMirrors{srv.URL}, handler)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": wantMD5},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if res.IsError {
		t.Fatalf("a canceled download should be a non-error result; got %+v", res.Content)
	}
	if elicits.Load() != 1 {
		t.Errorf("elicitation handler invoked %d times, want 1", elicits.Load())
	}
	if cdnGET.Load() != 0 {
		t.Errorf("a canceled download fetched the file body %d time(s), want 0", cdnGET.Load())
	}
	out := decodeDownloadOutput(t, res)
	if out.Path != "" {
		t.Errorf("a canceled download must not save a file, but Path=%q", out.Path)
	}
	if entries, _ := os.ReadDir(cfg.DownloadDir); len(entries) != 0 {
		t.Errorf("a canceled download wrote %d file(s) to disk, want 0", len(entries))
	}
}

// catalogConfirmMirror serves the whole book path a confirmed download walks — the
// json.php catalog record (file, then its edition), then ads.php → get.php → CDN —
// and counts the resolve step (ads.php) and the CDN's HEAD and GET separately. The
// counters are what let a test prove how many times ONE tool call resolved the
// item: the elicitation protocol runs the handler twice, so a prompt that resolves
// eagerly shows up here as a second ads.php hit.
//
// The record's filesize matches the payload, so the size the confirmation quotes
// can be checked against the file that is actually served.
func catalogConfirmMirror(t *testing.T, payload []byte) (srv *httptest.Server, ads, cdnGET, cdnHEAD *atomic.Int32) {
	t.Helper()
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])
	var adsHits, getHits, headHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("object") == "e" {
			_, _ = w.Write([]byte(`{"55":{"title":"Confirmed Book","author":"A. Author","year":"2020"}}`))
			return
		}
		fmt.Fprintf(w, `{"93485370":{"md5":%q,"extension":"pdf","filesize":"%d","editions":{"55":{"e_id":"55"}}}}`,
			wantMD5, len(payload))
	})
	mux.HandleFunc("/ads.php", func(w http.ResponseWriter, _ *http.Request) {
		adsHits.Add(1)
		fmt.Fprintf(w, `<html><a href="get.php?md5=%s&key=TESTKEY123">GET</a></html>`, wantMD5)
	})
	mux.HandleFunc("/get.php", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/cdn/file", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/cdn/file", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			headHits.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			return
		}
		getHits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &adsHits, &getHits, &headHits
}

// TestDownloadTool_ConfirmResolvesItemOnce is the regression test for the double
// resolution: one confirmed download must reach the mirror's resolve endpoint
// (ads.php) exactly ONCE, and must never probe the CDN with a HEAD.
//
// The elicitation protocol runs the download handler twice for a single tool call
// — once to put the question, once to act on the answer — and the confirmation
// prompt used to measure the file live, resolving the item through the whole
// mirror chain on each pass. That cost every confirmed download a duplicate
// resolution and doubled the traffic this server puts on a third party. The size
// now comes from the catalog record the call already fetches to name the file, so
// the asking pass makes no request of its own at all.
func TestDownloadTool_ConfirmResolvesItemOnce(t *testing.T) {
	payload := []byte("%PDF-1.4 resolve-once book payload")
	srv, ads, cdnGET, cdnHEAD := catalogConfirmMirror(t, payload)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])

	cfg := confirmConfig(t)
	var elicits atomic.Int32
	var prompt string
	handler := func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		elicits.Add(1)
		prompt = req.Params.Message
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}
	session := newConfirmSession(t, cfg, staticMirrors{srv.URL}, handler)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": wantMD5},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if res.IsError {
		t.Fatalf("an accepted download should not be a tool error: %+v", res.Content)
	}
	if elicits.Load() != 1 {
		t.Fatalf("elicitation handler invoked %d times, want 1", elicits.Load())
	}
	if got := ads.Load(); got != 1 {
		t.Errorf("one confirmed download resolved the mirror %d time(s), want exactly 1", got)
	}
	if got := cdnHEAD.Load(); got != 0 {
		t.Errorf("the confirmation issued %d live size probe(s), want 0 (size comes from the catalog record)", got)
	}
	if got := cdnGET.Load(); got != 1 {
		t.Errorf("the file body was fetched %d time(s), want exactly 1", got)
	}
	// The prompt still states a size — the catalog's, which here matches the bytes
	// actually served.
	if want := humanBytes(int64(len(payload))); !strings.Contains(prompt, "("+want+")") {
		t.Errorf("confirmation prompt = %q, want it to quote the catalog size %q", prompt, want)
	}
	out := decodeDownloadOutput(t, res)
	if out.Path == "" {
		t.Fatalf("accepted download should report a saved path; got %+v", out)
	}
	if _, statErr := os.Stat(out.Path); statErr != nil {
		t.Errorf("accepted download did not write the file: %v", statErr)
	}
}

// TestDownloadTool_ConfirmUnknownSizeOmitsClause covers the other half of the
// size clause: a catalog record with no usable filesize leaves the prompt without
// one, rather than sending the server off to measure the file. The download still
// proceeds normally on acceptance.
func TestDownloadTool_ConfirmUnknownSizeOmitsClause(t *testing.T) {
	payload := []byte("%PDF-1.4 unknown-size book payload")
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])
	var cdnHEAD atomic.Int32
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, _ *http.Request) {
		// A record whose filesize is not a number this server will read as one.
		fmt.Fprintf(w, `{"93485370":{"md5":%q,"extension":"pdf","filesize":"unknown"}}`, wantMD5)
	})
	mux.HandleFunc("/ads.php", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<html><a href="get.php?md5=%s&key=TESTKEY123">GET</a></html>`, wantMD5)
	})
	mux.HandleFunc("/get.php", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/cdn/file", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/cdn/file", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			cdnHEAD.Add(1)
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	var prompt string
	handler := func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		prompt = req.Params.Message
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}
	session := newConfirmSession(t, confirmConfig(t), staticMirrors{srv.URL}, handler)

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"md5": wantMD5},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if res.IsError {
		t.Fatalf("an accepted download should not be a tool error: %+v", res.Content)
	}
	if strings.Contains(prompt, "(") {
		t.Errorf("confirmation prompt = %q, want no size clause when the catalog reports none", prompt)
	}
	if got := cdnHEAD.Load(); got != 0 {
		t.Errorf("an unknown size triggered %d live probe(s), want 0", got)
	}
}

// unpaywallElicitServer serves the Unpaywall lookup for the download-tool
// elicitation tests: it records how many lookups it received and the last email
// query parameter, and always replies with an open-access record. resolve_only never
// fetches the PDF, so the url_for_pdf value is a static placeholder.
func unpaywallElicitServer(t *testing.T) (base string, lookups *atomic.Int32, lastEmail *string) {
	t.Helper()
	var hits atomic.Int32
	var email string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		email = r.URL.Query().Get("email")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"is_oa":true,"best_oa_location":{"url_for_pdf":"https://cdn.example/oa.pdf"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &hits, &email
}

// newElicitDownloadSession registers the tools on a client (built with the given
// config and options) whose MCP client advertises elicitation via handler (nil = no
// capability, exercising the fallback path). It returns a live session for CallTool.
func newElicitDownloadSession(t *testing.T, cfg *config.Config, handler func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error), opts ...libgen.Option) *mcp.ClientSession {
	t.Helper()
	client := libgen.New(staticMirrors{}, cfg, opts...)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"},
		&mcp.ClientOptions{ElicitationHandler: handler})
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// elicitDownloadConfig is a config with NO Unpaywall email and only "unpaywall"
// enabled, so the default chain is empty and any Unpaywall resolution can only come
// from the on-demand per-call email path (never a live Sci-Hub call).
func elicitDownloadConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		DownloadDir:   t.TempDir(),
		Timeout:       5 * time.Second,
		RateRPS:       1000,
		RateBurst:     100,
		RetryAttempts: 1,
		Sources:       []string{"unpaywall"},
	}
}

// decodeDownloadOutput unmarshals a download tool result's structured content into
// the full DownloadOutput (including the resolve_only Resolved link).
func decodeDownloadOutput(t *testing.T, res *mcp.CallToolResult) DownloadOutput {
	t.Helper()
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out DownloadOutput
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	return out
}

// TestDownloadTool_ElicitsUnpaywallEmailOnAccept verifies the on-demand email flow:
// with no configured Unpaywall email and a client that accepts the elicitation with
// an email, a resolve_only DOI download consults Unpaywall using the elicited email
// (for this request only) and resolves the link via the "unpaywall" source.
func TestDownloadTool_ElicitsUnpaywallEmailOnAccept(t *testing.T) {
	base, lookups, lastEmail := unpaywallElicitServer(t)
	handler := func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"email": "asked@example.com"}}, nil
	}
	session := newElicitDownloadSession(t, elicitDownloadConfig(t), handler, libgen.WithUnpaywallBaseURL(base))

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"doi": "10.1/x", "resolve_only": true},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if res.IsError {
		t.Fatalf("download with an accepted email should not be a tool error: %+v", res.Content)
	}
	out := decodeDownloadOutput(t, res)
	if out.Resolved == nil || out.Resolved.Source != "unpaywall" {
		t.Fatalf("expected a resolved link from unpaywall, got %+v", out.Resolved)
	}
	if lookups.Load() != 1 {
		t.Errorf("Unpaywall lookups = %d, want 1", lookups.Load())
	}
	if *lastEmail != "asked@example.com" {
		t.Errorf("Unpaywall received email = %q, want the elicited %q", *lastEmail, "asked@example.com")
	}
}

// TestDownloadTool_ElicitDeclineFallsBack verifies the deterministic fallback: when
// the client supports elicitation but the user declines, no email is used, Unpaywall
// is not consulted (0 lookups), and the DOI download fails with no usable source —
// exactly today's behavior for a server with no configured email.
func TestDownloadTool_ElicitDeclineFallsBack(t *testing.T) {
	base, lookups, _ := unpaywallElicitServer(t)
	handler := func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	session := newElicitDownloadSession(t, elicitDownloadConfig(t), handler, libgen.WithUnpaywallBaseURL(base))

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"doi": "10.1/x", "resolve_only": true},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if !res.IsError {
		t.Fatal("a DOI download with a declined email and no configured email should be a tool error")
	}
	if lookups.Load() != 0 {
		t.Errorf("Unpaywall lookups = %d after a decline, want 0", lookups.Load())
	}
}

// TestDownloadTool_NoElicitCapabilityFallsBack verifies that a client which did NOT
// advertise elicitation is never prompted: no elicitation is attempted, Unpaywall is
// not consulted (0 lookups), and the DOI download fails just as it does today. This
// guards the headless/CI path stays byte-identical.
func TestDownloadTool_NoElicitCapabilityFallsBack(t *testing.T) {
	base, lookups, _ := unpaywallElicitServer(t)
	// nil handler → the client advertises no elicitation capability.
	session := newElicitDownloadSession(t, elicitDownloadConfig(t), nil, libgen.WithUnpaywallBaseURL(base))

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"doi": "10.1/x", "resolve_only": true},
	})
	if err != nil {
		t.Fatalf("CallTool(download) transport error = %v", err)
	}
	if !res.IsError {
		t.Fatal("a DOI download with no elicitation capability and no configured email should be a tool error")
	}
	if lookups.Load() != 0 {
		t.Errorf("Unpaywall lookups = %d without elicitation, want 0", lookups.Load())
	}
}

// TestLooksLikeEmail verifies the light email sanity check accepts plausible
// addresses and rejects malformed ones without over-validating.
func TestLooksLikeEmail(t *testing.T) {
	valid := []string{"a@b.co", "you@example.com", "x.y@sub.domain.org"}
	for _, e := range valid {
		t.Run(e, func(t *testing.T) {
			if !looksLikeEmail(e) {
				t.Errorf("looksLikeEmail(%q) = false, want true", e)
			}
		})
	}
	invalid := []string{"", "nope", "@example.com", "a@b", "a@b.", "a@.com", "a)b@c.d", "a(b@c.d"}
	for _, e := range invalid {
		t.Run(e, func(t *testing.T) {
			if looksLikeEmail(e) {
				t.Errorf("looksLikeEmail(%q) = true, want false", e)
			}
		})
	}
	// A trimmed, plausible address must survive the handler's TrimSpace + check.
	if !looksLikeEmail(strings.TrimSpace("  ok@ok.io  ")) {
		t.Error("looksLikeEmail should accept a trimmed plausible address")
	}
}

// TestEnrichmentNextStep_NoData verifies the helper returns an empty string when
// there is no Crossref enrichment to report (nil enrichment or nil Crossref).
func TestEnrichmentNextStep_NoData(t *testing.T) {
	if got := enrichmentNextStep(nil); got != "" {
		t.Errorf("nil enrichment: got %q, want empty", got)
	}
	if got := enrichmentNextStep(&libgen.Enrichment{}); got != "" {
		t.Errorf("nil Crossref: got %q, want empty", got)
	}
	// Crossref present but with no reportable fields → still empty.
	if got := enrichmentNextStep(&libgen.Enrichment{Crossref: &libgen.CrossrefWork{}}); got != "" {
		t.Errorf("empty Crossref: got %q, want empty", got)
	}
}

// TestEnrichmentNextStep_Facts verifies the helper names the journal, year and
// citation count so the model surfaces them, and escapes the untrusted journal.
func TestEnrichmentNextStep_Facts(t *testing.T) {
	step := enrichmentNextStep(&libgen.Enrichment{Crossref: &libgen.CrossrefWork{
		ContainerTitle: "Cell",
		PublishedYear:  2011,
		CitationCount:  56374,
	}})
	for _, want := range []string{"Cell", "2011", "56374", "journal"} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(step, want) {
				t.Errorf("next step %q should mention %q", step, want)
			}
		})
	}
	// An untrusted journal title with a newline must be neutralized (no raw newline).
	evil := enrichmentNextStep(&libgen.Enrichment{Crossref: &libgen.CrossrefWork{ContainerTitle: "Evil\nJournal"}})
	if strings.Contains(evil, "Evil\nJournal") {
		t.Errorf("untrusted journal title must be escaped, got %q", evil)
	}
}

// TestDetailsEnrich_AppendsNextStep drives detailsEnrich against an httptest
// Crossref server: with a DOI in the edition record and enrichment enabled, it
// must populate out.Enrichment and append an enrichment next-step naming the
// journal and citation count, covering the enrichment wiring end to end.
func TestDetailsEnrich_AppendsNextStep(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok","message":{` +
			`"container-title":["Cell"],"published":{"date-parts":[[2011,3,1]]},` +
			`"is-referenced-by-count":56374,"subject":["Oncology"]}}`))
	}))
	defer srv.Close()

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{"http://127.0.0.1:0"}, cfg,
		libgen.WithEnrichBaseURLs(srv.URL, "http://openlibrary.invalid"))

	out := DetailsOutput{Edition: map[string]any{"doi": "10.1016/j.cell.2011.02.013"}}
	detailsEnrich(context.Background(), client, &out)

	if out.Enrichment == nil || out.Enrichment.Crossref == nil {
		t.Fatalf("expected Crossref enrichment, got %+v", out.Enrichment)
	}
	if out.Enrichment.Crossref.ContainerTitle != "Cell" {
		t.Errorf("journal = %q, want Cell", out.Enrichment.Crossref.ContainerTitle)
	}
	joined := strings.Join(out.NextSteps, " ")
	for _, want := range []string{"Cell", "56374"} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(joined, want) {
				t.Errorf("next_steps should mention %q; got %q", want, joined)
			}
		})
	}
}

// TestDetailsEnrich_NoDOINoStep verifies detailsEnrich adds nothing when the
// record carries no DOI/ISBN (Enrich returns nil, so no next-step is appended).
func TestDetailsEnrich_NoDOINoStep(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{"http://127.0.0.1:0"}, cfg)
	out := DetailsOutput{Edition: map[string]any{"title": "No identifiers here"}}
	detailsEnrich(context.Background(), client, &out)
	if out.Enrichment != nil {
		t.Errorf("no DOI/ISBN should yield nil enrichment, got %+v", out.Enrichment)
	}
	if len(out.NextSteps) != 0 {
		t.Errorf("no enrichment should append no next-step, got %v", out.NextSteps)
	}
}

// oaArxivFeed is a one-entry arXiv Atom feed carrying a DOI and an explicit PDF
// link, standing in for the live arXiv API in the open-access search tests.
const oaArxivFeed = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:arxiv="http://arxiv.org/schemas/atom">
  <entry>
    <id>http://arxiv.org/abs/2101.00001v1</id>
    <published>2021-01-15T00:00:00Z</published>
    <title>Attention Is All You Need</title>
    <author><name>Ashish Vaswani</name></author>
    <arxiv:doi>10.1000/xyz123</arxiv:doi>
    <link title="pdf" href="http://arxiv.org/pdf/2101.00001v1" rel="related" type="application/pdf"/>
  </entry>
</feed>`

// oaCrossrefWorks is a one-item Crossref works response used by the open-access
// search tests; it carries a distinct DOI so it is not deduped against arXiv.
const oaCrossrefWorks = `{"message":{"items":[
  {"DOI":"10.2000/crossref-only","title":["A Crossref Paper"],
   "author":[{"given":"Grace","family":"Hopper"}],
   "issued":{"date-parts":[[2019]]},
   "license":[{"URL":"http://creativecommons.org/licenses/by/4.0/"}]}
]}}`

// oaOpenLibraryDocs is a one-doc OpenLibrary search response used by the
// open-access search tests, resolving a title to an ISBN.
const oaOpenLibraryDocs = `{"docs":[
  {"title":"An OpenLibrary Book","author_name":["Ada Lovelace"],
   "first_publish_year":1843,"isbn":["9780000000001"],"key":"/works/OL1W"}
]}`

// oaDblpHits is a one-record dblp SPARQL results document used by the
// extra-source search tests; it carries a distinct DOI so it is not deduped
// against the others.
const oaDblpHits = `{"head":{"vars":["title","year","venues","doi","authors"]},"results":{"bindings":[{
  "title":{"type":"literal","value":"A Conference Paper."},
  "year":{"type":"literal","value":"2018"},
  "venues":{"type":"literal","value":"DAC"},
  "doi":{"type":"uri","value":"https://doi.org/10.3000/dblp-only"},
  "authors":{"type":"literal","value":"1 Edsger W. Dijkstra"}}]}}`

// oaPubMedSearch is a one-PMID esearch response, and oaPubMedSummary the matching
// esummary record, used by the extra-source search tests. The DOI is distinct so the
// hit is not deduped against the others.
const (
	oaPubMedSearch  = `{"esearchresult":{"count":"1","idlist":["12345678"]}}`
	oaPubMedSummary = `{"result":{"uids":["12345678"],
  "12345678":{"uid":"12345678","title":"A Biomedical Paper.","pubdate":"2020 Mar 4",
   "fulljournalname":"Journal of Tests","authors":[{"name":"Doudna JA"}],
   "articleids":[{"idtype":"pubmed","value":"12345678"},
                 {"idtype":"doi","value":"10.4000/pubmed-only"}]}}}`
)

// oaEricDocs is a one-doc ERIC search response used by the extra-source search tests.
// It is a hosted ED report: no DOI at all, so it is deduped against nothing, and an
// e_fulltextauth flag of 1 so the hit must reach the caller carrying the deterministic
// files.eric.ed.gov URL that is the only way to obtain it.
const oaEricDocs = `{"response":{"numFound":1,"start":0,"docs":[
  {"id":"ED427241","title":"An Education Technical Report.",
   "author":["Drennon, Cassandra"],"publicationdateyear":1998,
   "institution":["Virginia Commonwealth Univ., Richmond."],"e_fulltextauth":1}
]}}`

// oaDiscoveryServers spins up an httptest server for every network-backed discovery
// provider, points the discovery package at them for the duration of the test, and
// returns a counter of the total discovery requests observed so a test can assert
// whether discovery was called at all.
func oaDiscoveryServers(t *testing.T) *int32 {
	t.Helper()
	var hits int32
	body := func(payload string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&hits, 1)
			_, _ = w.Write([]byte(payload))
		}
	}
	arxiv := httptest.NewServer(body(oaArxivFeed))
	crossref := httptest.NewServer(body(oaCrossrefWorks))
	openLibrary := httptest.NewServer(body(oaOpenLibraryDocs))
	dblp := httptest.NewServer(body(oaDblpHits))
	// PubMed takes two hops against distinct paths on one host.
	pubmedMux := http.NewServeMux()
	pubmedMux.HandleFunc("/esearch.fcgi", body(oaPubMedSearch))
	pubmedMux.HandleFunc("/esummary.fcgi", body(oaPubMedSummary))
	pubmed := httptest.NewServer(pubmedMux)
	eric := httptest.NewServer(body(oaEricDocs))

	restore := discovery.SetBasesForTest(discovery.ProviderBases{
		Arxiv: arxiv.URL, Crossref: crossref.URL, OpenLibrary: openLibrary.URL,
		DBLP: dblp.URL, PubMed: pubmed.URL, ERIC: eric.URL,
	})
	t.Cleanup(func() {
		restore()
		arxiv.Close()
		crossref.Close()
		openLibrary.Close()
		dblp.Close()
		pubmed.Close()
		eric.Close()
	})
	return &hits
}

// oaSession builds a search-capable MCP session against the libgen book fixtures
// with the given extra-sources deployment default, so the escalation tests can
// drive the real search handler end to end.
func oaSession(t *testing.T, mode config.ExtraSourcesMode) *mcp.ClientSession {
	t.Helper()
	searchHTML := mustReadFile(t, "../libgen/testdata/search_books.html")
	mux := http.NewServeMux()
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(searchHTML) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := &config.Config{
		DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100,
		RetryAttempts: 1, UnpaywallEmail: "test@example.com", ExtraSources: mode,
	}
	return newDownloadSession(t, cfg, staticMirrors{srv.URL})
}

// oaSearchOutput calls the search tool and decodes the open_access slice from its
// structured content.
func oaSearchOutput(t *testing.T, session *mcp.ClientSession, args map[string]any) []discovery.DiscoveryResult {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "search", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("search tool error: %v", res.Content)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		OpenAccess []discovery.DiscoveryResult `json:"open_access"`
	}
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	return out.OpenAccess
}

// assertEricHitIsFetchable checks the property the ERIC integration rests on: the
// hosted report reaches the caller with no DOI — download and read have no key for it
// — but with the deterministic files.eric.ed.gov URL and an open-access flag, which is
// the stated way to obtain the file.
func assertEricHitIsFetchable(t *testing.T, hits []discovery.DiscoveryResult) {
	t.Helper()
	for _, h := range hits {
		if h.Origin != "eric" {
			continue
		}
		if h.DOI != "" {
			t.Errorf("eric hit DOI = %q, want empty for a report with no DOI", h.DOI)
		}
		if h.PDFURL != "https://files.eric.ed.gov/fulltext/ED427241.pdf" {
			t.Errorf("eric hit PDFURL = %q, want the hosted full-text URL", h.PDFURL)
		}
		if !h.OpenAccess {
			t.Error("eric hit OpenAccess = false, want true for a hosted full text")
		}
		return
	}
	t.Error("no eric hit in the open-access list")
}

// TestSearchTool_OpenAccessOptIn verifies the per-call opt-in: with
// extra_sources=always the search output carries origin-labeled OA hits and the
// discovery servers were called; with extra_sources=never the OA slice is empty
// and NO discovery request is made.
func TestSearchTool_OpenAccessOptIn(t *testing.T) {
	hits := oaDiscoveryServers(t)
	session := oaSession(t, config.ExtraSourcesAuto)

	oa := oaSearchOutput(t, session, map[string]any{"query": "golang", "extra_sources": "always"})
	if len(oa) == 0 {
		t.Fatalf("open_access should be populated when opted in, got none")
	}
	if atomic.LoadInt32(hits) == 0 {
		t.Errorf("discovery servers were never called despite opt-in")
	}
	origins := map[string]bool{}
	for _, r := range oa {
		origins[r.Origin] = true
	}
	for _, want := range []string{"arxiv", "crossref", "openlibrary", "dblp", "pubmed", "eric"} {
		t.Run(want, func(t *testing.T) {
			if !origins[want] {
				t.Errorf("expected a hit labeled %q, got origins %v", want, origins)
			}
		})
	}
	assertEricHitIsFetchable(t, oa)

	atomic.StoreInt32(hits, 0)
	off := oaSearchOutput(t, session, map[string]any{"query": "golang", "extra_sources": "never"})
	if len(off) != 0 {
		t.Errorf("open_access should be empty when opted out, got %d", len(off))
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Errorf("discovery was called %d times when opted out, want 0", got)
	}
}

// TestSearchTool_OpenAccessDefaultOff verifies that in auto mode with catalog
// hits present, discovery stays off and unqueried — the common path stays cheap.
func TestSearchTool_OpenAccessDefaultOff(t *testing.T) {
	hits := oaDiscoveryServers(t)
	session := oaSession(t, config.ExtraSourcesAuto)
	oa := oaSearchOutput(t, session, map[string]any{"query": "golang"})
	if len(oa) != 0 {
		t.Errorf("open_access should be empty by default with catalog hits, got %d", len(oa))
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Errorf("discovery was called %d times by default, want 0", got)
	}
}

// TestShouldEscalate covers the trigger matrix across all three modes.
func TestShouldEscalate(t *testing.T) {
	cases := []struct {
		name string
		mode config.ExtraSourcesMode
		hits int
		err  error
		want bool
	}{
		{"auto, catalog answered", config.ExtraSourcesAuto, 3, nil, false},
		{"auto, catalog empty", config.ExtraSourcesAuto, 0, nil, true},
		{"auto, catalog failed", config.ExtraSourcesAuto, 0, errors.New("mirrors down"), true},
		{"always, catalog answered", config.ExtraSourcesAlways, 3, nil, true},
		{"always, catalog empty", config.ExtraSourcesAlways, 0, nil, true},
		{"never, catalog empty", config.ExtraSourcesNever, 0, nil, false},
		{"never, catalog failed", config.ExtraSourcesNever, 0, errors.New("down"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldEscalate(tc.mode, tc.hits, tc.err); got != tc.want {
				t.Fatalf("shouldEscalate = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestResolveExtraModePrecedence verifies an explicit per-call mode overrides the
// deployment default in either direction, that a blank value defers to it, and that
// an unrecognized value is rejected rather than silently ignored.
func TestResolveExtraModePrecedence(t *testing.T) {
	cfg := &config.Config{ExtraSources: config.ExtraSourcesAlways}

	if got, err := resolveExtraMode(SearchInput{}, cfg); err != nil || got != config.ExtraSourcesAlways {
		t.Fatalf("blank = (%q, %v), want the deployment default", got, err)
	}
	if got, err := resolveExtraMode(SearchInput{ExtraSources: "never"}, cfg); err != nil || got != config.ExtraSourcesNever {
		t.Fatalf("explicit never = (%q, %v), want never", got, err)
	}
	if _, err := resolveExtraMode(SearchInput{ExtraSources: "sometimes"}, cfg); err == nil {
		t.Fatal("an unknown per-call mode must be rejected")
	}
}

// TestDeploymentNeverCannotBeOverridden verifies never is a lock, not a default.
// It exists so a deployment can guarantee it never contacts the extra providers;
// a caller able to ask for them anyway would make that guarantee worthless — and a
// live evaluator run caught a model doing exactly that, retrying with always after
// an empty catalog search.
func TestDeploymentNeverCannotBeOverridden(t *testing.T) {
	cfg := &config.Config{ExtraSources: config.ExtraSourcesNever}
	for _, asked := range []string{"", "auto", "always", "never"} {
		t.Run(asked, func(t *testing.T) {
			got, err := resolveExtraMode(SearchInput{ExtraSources: asked}, cfg)
			if err != nil {
				t.Fatalf("extra_sources=%q returned an error: %v", asked, err)
			}
			if got != config.ExtraSourcesNever {
				t.Errorf("extra_sources=%q resolved to %q against a never deployment; want never", asked, got)
			}
		})
	}
}

// TestForcedEscalationIsAlwaysModeOnly verifies only the always mode is forced.
// auto depends on the catalog's outcome and never must not run the extras at all,
// so neither may start before the catalog has answered.
func TestForcedEscalationIsAlwaysModeOnly(t *testing.T) {
	cases := map[config.ExtraSourcesMode]bool{
		config.ExtraSourcesAlways: true,
		config.ExtraSourcesAuto:   false,
		config.ExtraSourcesNever:  false,
	}
	for mode, want := range cases {
		t.Run(string(mode), func(t *testing.T) {
			if got := forcedEscalation(mode); got != want {
				t.Errorf("forcedEscalation(%q) = %v, want %v", mode, got, want)
			}
		})
	}
}

// rendezvousTimeout bounds how long one side of the concurrency rendezvous waits
// for the other. A sequential implementation waits it out in full and then fails,
// so a regression reports a clear error instead of hanging the suite.
const rendezvousTimeout = 3 * time.Second

// TestProgressNotifierLogsAnUndeliveredNotification covers the send-failure
// branch: emission is best-effort, so a notification that cannot be delivered
// must not panic, block or surface to the caller — but it must no longer vanish
// silently, because a drop in transit is otherwise indistinguishable from a
// notification that was never emitted.
//
// A canceled context is the deterministic way to make the send fail; provoking a
// real transport failure would race the connection's teardown.
//
// It does not call t.Parallel: it swaps the process-wide default logger.
func TestProgressNotifierLogsAnUndeliveredNotification(t *testing.T) {
	logs := captureToolsLog(t)

	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "0.0.1"}, nil)
	st, ct := mcp.NewInMemoryTransports()
	session, err := server.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatalf("server.Connect() error = %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	clientSession, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil).
		Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	params := &mcp.CallToolParamsRaw{Name: "download"}
	params.SetProgressToken("tok-undeliverable")
	notify := progressNotifier(ctx, &mcp.CallToolRequest{Session: session, Params: params})
	if notify == nil {
		t.Fatal("progressNotifier returned nil for a request carrying a progress token")
	}

	notify(7, 11) // must return normally despite the send failing

	if got := logs.String(); !strings.Contains(got, "progress notification not delivered") {
		t.Errorf("an undelivered notification was not logged; got:\n%s", got)
	}
}

// captureToolsLog redirects slog to a buffer for the duration of the test and
// returns it.
func captureToolsLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return &buf
}

// progressGrace bounds how long a progress assertion waits for the first
// notification to reach the client's handler.
const progressGrace = 3 * time.Second

// awaitProgress waits for the first progress notification to reach the
// client's handler, and fails when none arrives within progressGrace.
//
// It waits rather than requiring the notification to have already arrived,
// because the ordering the earlier assertion rested on is not one the protocol
// gives. The server writes the notification before the result, so it is on the
// wire first — but the client dispatches a notification to its handler on a
// different goroutine than the one resuming CallTool, and nothing orders the
// two. On a loaded runner the reply wins.
//
// That assertion was left in deliberately, failing on the race as well as on a
// missing notification, so the next occurrence would explain itself rather than
// be waited out. It did, on 2026-09-20, saying in its own words that the
// assertion raced delivery — on a pull request that touched neither file. The
// question it was asked is answered, and this is the answer.
//
// What is still asserted is what the test is about: a notification is emitted,
// and its values are the ones the caller should see. Only the claim about when
// it lands is gone, and that claim was never the server's to keep.
func awaitProgress(t *testing.T, what string, count func() int) {
	t.Helper()
	deadline := time.Now().Add(progressGrace)
	for time.Now().Before(deadline) {
		if count() > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s: no progress notification arrived, even %s after the tool call returned "+
		"— it was never emitted, or it was dropped in transit", what, progressGrace)
}

// awaitPeer blocks until peer is closed, reporting a failure if the wait times out.
// It is called from httptest handler goroutines, so it uses t.Errorf (safe from any
// goroutine) rather than t.Fatalf.
func awaitPeer(t *testing.T, peer <-chan struct{}, side string) {
	t.Helper()
	select {
	case <-peer:
	case <-time.After(rendezvousTimeout):
		t.Errorf("%s ran without its counterpart in flight: the forced path is still sequential", side)
	}
}

// TestForcedSearchQueriesExtrasConcurrently verifies the extra searchers are already
// in flight while the catalog is still being queried, so a forced search costs one
// round of latency rather than two.
//
// Both sides announce themselves and then wait for the other: run sequentially,
// whichever side goes first waits out rendezvousTimeout and fails; run concurrently,
// both proceed at once.
func TestForcedSearchQueriesExtrasConcurrently(t *testing.T) {
	catalogEntered, extraEntered := make(chan struct{}), make(chan struct{})
	var catalogOnce, extraOnce sync.Once

	searchHTML := mustReadFile(t, "../libgen/testdata/search_books.html")
	mux := http.NewServeMux()
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, _ *http.Request) {
		catalogOnce.Do(func() { close(catalogEntered) })
		awaitPeer(t, extraEntered, "the catalog search")
		_, _ = w.Write(searchHTML)
	})
	catalog := httptest.NewServer(mux)
	t.Cleanup(catalog.Close)

	// arXiv stands in for the extra searchers: Federate runs them concurrently, so
	// one of them reaching the rendezvous proves the whole set was started early.
	arxiv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		extraOnce.Do(func() { close(extraEntered) })
		awaitPeer(t, catalogEntered, "the extra searchers")
		_, _ = w.Write([]byte(oaArxivFeed))
	}))
	quiet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(func() { arxiv.Close(); quiet.Close() })
	restore := discovery.SetBasesForTest(discovery.ProviderBases{
		Arxiv: arxiv.URL, Crossref: quiet.URL, OpenLibrary: quiet.URL,
		DBLP: quiet.URL, PubMed: quiet.URL,
	})
	t.Cleanup(restore)

	cfg := &config.Config{
		DownloadDir: t.TempDir(), Timeout: 10 * time.Second, RateRPS: 1000, RateBurst: 100,
		RetryAttempts: 1, UnpaywallEmail: "test@example.com", ExtraSources: config.ExtraSourcesAlways,
	}
	handler := searchHandler(libgen.New(staticMirrors{catalog.URL}, cfg), cfg, staticMirrors{quiet.URL})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := handler(ctx, nil, SearchInput{Query: "golang"}); err != nil {
		t.Fatalf("forced search failed: %v", err)
	}
}

// TestMergeExtraHitsSplitsByKeySpace verifies md5-keyed hits join the catalog
// results labeled by origin, DOI-keyed hits go to the open-access list, and an
// md5 already in the catalog is dropped so the richer catalog record survives.
func TestMergeExtraHitsSplitsByKeySpace(t *testing.T) {
	const dupMD5 = "d64efd386ed7227592499460aca2044b"
	out := &SearchOutput{Results: []libgen.Result{
		{MD5: dupMD5, Title: "Already in the catalog", Origin: "libgen", Extension: "pdf"},
	}}

	mergeExtraHits(out, []discovery.DiscoveryResult{
		{Origin: "annas", MD5: dupMD5, Title: "Duplicate from Anna's"},
		{Origin: "annas", MD5: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Title: "New book"},
		{Origin: "arxiv", DOI: "10.1/x", Title: "A paper", OpenAccess: true},
	})

	if len(out.Results) != 2 {
		t.Fatalf("Results = %d, want the catalog entry plus one new md5 hit", len(out.Results))
	}
	if out.Results[0].Title != "Already in the catalog" {
		t.Errorf("the catalog record must win the md5 collision, got %q", out.Results[0].Title)
	}
	if out.Results[1].Origin != "annas" || out.Results[1].MD5 != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Errorf("Results[1] = %+v, want the new Anna's hit labeled annas", out.Results[1])
	}
	if len(out.OpenAccess) != 1 || out.OpenAccess[0].Origin != "arxiv" {
		t.Errorf("OpenAccess = %+v, want only the DOI-keyed hit", out.OpenAccess)
	}
}

// mustReadFile reads a fixture file, failing the test on error.
func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestHumanBytes covers every arm of humanBytes: sub-KiB counts render as "N B",
// and larger counts step through the K/M/G prefixes with one decimal (base-1024).
func TestHumanBytes(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{500, "500 B"},
		{1023, "1023 B"},
		{1536, "1.5 KB"},
		{5 * 1024 * 1024, "5.0 MB"},
		{2 * 1024 * 1024 * 1024, "2.0 GB"},
	}
	for _, tc := range cases {
		t.Run(tc.want, func(t *testing.T) {
			if got := humanBytes(tc.n); got != tc.want {
				t.Errorf("humanBytes(%d) = %q, want %q", tc.n, got, tc.want)
			}
		})
	}
}

// TestDeclinedDownload_ResolveError covers declinedDownload's resolve-failure arm:
// when the direct link cannot be resolved, it still returns the decline guidance
// (no Resolved link, a single next-step) rather than failing the request.
func TestDeclinedDownload_ResolveError(t *testing.T) {
	res, out := declinedDownload(context.Background(), failingReadClient(t),
		libgen.Item{MD5: "0123456789abcdef0123456789abcdef"}, "")
	if res == nil {
		t.Fatal("declinedDownload should always return a result")
	}
	if out.Resolved != nil {
		t.Errorf("a resolve failure should leave Resolved nil, got %+v", out.Resolved)
	}
	if len(out.NextSteps) != 1 {
		t.Errorf("resolve-failure decline should carry exactly the guidance step, got %v", out.NextSteps)
	}
}

// TestDetailsHandler_EnrichEnabled covers detailsHandler's enrichment arm: with
// Enrich requested and enabled, the handler invokes the enrichment path. The
// served record carries no doi/isbn, so enrichment resolves to nil without any
// network call, yet the enrich branch is still exercised and the record is
// returned normally.
func TestDetailsHandler_EnrichEnabled(t *testing.T) {
	const md5 = "0123456789abcdef0123456789abcdef"
	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, _ *http.Request) {
		// A single file record with a title but no editions and no doi/isbn.
		fmt.Fprintf(w, `{"777":{"md5":%q,"title":"Enrich Me"}}`, md5)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1, EnrichEnabled: true}
	client := libgen.New(staticMirrors{srv.URL}, cfg)
	h := detailsHandler(client, cfg, nil)

	res, out, err := h(context.Background(), &mcp.CallToolRequest{}, DetailsInput{MD5: md5, Enrich: true})
	if err != nil {
		t.Fatalf("detailsHandler(enrich) error = %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("enrich details must not be a tool error, got %+v", res)
	}
	if out.File == nil || stringField(out.File, "title") != "Enrich Me" {
		t.Errorf("handler should return the file record, got %+v", out.File)
	}
	if out.Enrichment != nil {
		t.Errorf("a record with no doi/isbn should yield no enrichment, got %+v", out.Enrichment)
	}
}

// newUnpaywallProbeSession wires an in-memory MCP server exposing a "uprobe" tool
// that calls elicitUnpaywallEmail with a config/input built from the request, so
// tests can exercise its capability-gated branches through a real round-trip. A
// nil handler means the client advertises no elicitation capability.
func newUnpaywallProbeSession(t *testing.T, handler func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)) *mcp.ClientSession {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "uprobe", Description: "exercises elicitUnpaywallEmail for tests"},
		func(_ context.Context, req *mcp.CallToolRequest, in unpaywallProbeInput) (*mcp.CallToolResult, unpaywallProbeOutput, error) {
			cfg := &config.Config{UnpaywallEmail: in.ConfiguredEmail}
			round := newInputRound(req)
			email := elicitUnpaywallEmail(round, cfg, DownloadInput{DOI: in.DOI, Source: in.Source})
			if pending := round.needsInput(); pending != nil {
				return pending, unpaywallProbeOutput{}, nil
			}
			return nil, unpaywallProbeOutput{Email: email}, nil
		})

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"},
		&mcp.ClientOptions{ElicitationHandler: handler})
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

type unpaywallProbeInput struct {
	DOI             string `json:"doi,omitempty"`
	Source          string `json:"source,omitempty"`
	ConfiguredEmail string `json:"configured_email,omitempty"`
}

type unpaywallProbeOutput struct {
	Email string `json:"email"`
}

// callUprobe drives the uprobe tool once and returns the email elicitUnpaywallEmail
// produced.
func callUprobe(t *testing.T, session *mcp.ClientSession, in unpaywallProbeInput) string {
	t.Helper()
	args, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshaling uprobe input: %v", err)
	}
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "uprobe", Arguments: json.RawMessage(args)})
	if err != nil {
		t.Fatalf("CallTool(uprobe) failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("uprobe returned a tool error: %+v", res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshaling uprobe output: %v", err)
	}
	var out unpaywallProbeOutput
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		t.Fatalf("decoding uprobe output: %v", uerr)
	}
	return out.Email
}

// TestElicitUnpaywallEmail_NamedSource covers the named-source short-circuit: when
// a specific source is requested, the per-call Unpaywall prepend can never take
// effect, so elicitUnpaywallEmail returns "" without ever prompting (the handler,
// which would accept a valid email, must not be reached).
func TestElicitUnpaywallEmail_NamedSource(t *testing.T) {
	session := newUnpaywallProbeSession(t, acceptHandler(map[string]any{"email": "valid@example.com"}))
	if got := callUprobe(t, session, unpaywallProbeInput{DOI: "10.1/x", Source: "scihub"}); got != "" {
		t.Errorf("a named source should skip the prompt and return \"\", got %q", got)
	}
}

// TestElicitUnpaywallEmail_InvalidEmail covers the implausible-address arm: an
// accepted but malformed email fails the light sanity check, so the function
// collapses to "" and the caller falls back.
func TestElicitUnpaywallEmail_InvalidEmail(t *testing.T) {
	session := newUnpaywallProbeSession(t, acceptHandler(map[string]any{"email": "not-an-email"}))
	if got := callUprobe(t, session, unpaywallProbeInput{DOI: "10.1/x"}); got != "" {
		t.Errorf("an implausible email should yield \"\", got %q", got)
	}
}

// annasProbeInput drives the "aprobe" tool below: it carries the DownloadInput
// fields elicitAnnasKey branches on, plus the key the server is configured with.
type annasProbeInput struct {
	MD5           string `json:"md5,omitempty"`
	Source        string `json:"source,omitempty"`
	AnnasMember   bool   `json:"annas_member,omitempty"`
	ConfiguredKey string `json:"configured_key,omitempty"`
}

// annasProbeOutput carries the key elicitAnnasKey produced back to the test.
type annasProbeOutput struct {
	Key string `json:"key"`
}

// newAnnasProbeSession wires an in-memory MCP server exposing an "aprobe" tool
// that calls elicitAnnasKey with a config/input built from the request, so tests
// can exercise its capability-gated branches through a real round-trip. A nil
// handler means the client advertises no elicitation capability. It mirrors
// newUnpaywallProbeSession, the harness for the sibling credential prompt.
func newAnnasProbeSession(t *testing.T, handler func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)) *mcp.ClientSession {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "aprobe", Description: "exercises elicitAnnasKey for tests"},
		func(_ context.Context, req *mcp.CallToolRequest, in annasProbeInput) (*mcp.CallToolResult, annasProbeOutput, error) {
			cfg := &config.Config{AnnasKey: in.ConfiguredKey}
			round := newInputRound(req)
			key := elicitAnnasKey(round, cfg, DownloadInput{
				MD5: in.MD5, Source: in.Source, AnnasMember: in.AnnasMember,
			})
			if pending := round.needsInput(); pending != nil {
				return pending, annasProbeOutput{}, nil
			}
			return nil, annasProbeOutput{Key: key}, nil
		})

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"},
		&mcp.ClientOptions{ElicitationHandler: handler})
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

// callAprobe drives the aprobe tool once and returns the key elicitAnnasKey
// produced.
func callAprobe(t *testing.T, session *mcp.ClientSession, in annasProbeInput) string {
	t.Helper()
	args, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshaling aprobe input: %v", err)
	}
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "aprobe", Arguments: json.RawMessage(args)})
	if err != nil {
		t.Fatalf("CallTool(aprobe) failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("aprobe returned a tool error: %+v", res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshaling aprobe output: %v", err)
	}
	var out annasProbeOutput
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		t.Fatalf("decoding aprobe output: %v", uerr)
	}
	return out.Key
}

// annasMemberBook is the input shape that makes elicitAnnasKey prompt: an md5
// book download that explicitly opted in to the member tier.
var annasMemberBook = annasProbeInput{MD5: "0123456789abcdef0123456789abcdef", AnnasMember: true}

// TestElicitAnnasKey_AcceptedKeyIsUsed covers the happy path: an opted-in book
// download against a keyless server prompts the client, and the accepted secret
// comes back trimmed for use on this request only.
func TestElicitAnnasKey_AcceptedKeyIsUsed(t *testing.T) {
	session := newAnnasProbeSession(t, acceptHandler(map[string]any{"key": "  SECRET123  "}))
	if got := callAprobe(t, session, annasMemberBook); got != "SECRET123" {
		t.Errorf("an accepted key should come back trimmed, got %q", got)
	}
}

// TestElicitAnnasKey_PinnedAnnasSourceStillPrompts covers the one named source the
// per-call key can still take effect for: pinning source="annas" replaces the
// configured (keyless) source with one carrying the elicited key, so the prompt
// must still fire.
func TestElicitAnnasKey_PinnedAnnasSourceStillPrompts(t *testing.T) {
	session := newAnnasProbeSession(t, acceptHandler(map[string]any{"key": "SECRET123"}))
	in := annasMemberBook
	in.Source = "ANNAS" // case-insensitive by contract
	if got := callAprobe(t, session, in); got != "SECRET123" {
		t.Errorf("source=annas should still prompt for a key, got %q", got)
	}
}

// TestElicitAnnasKey_SkippedBranches covers every arm that must collapse to ""
// WITHOUT prompting. The handler would accept a key, so a non-empty result proves
// the prompt fired where it should not have: each of these is a dead-end question
// the user would be asked for nothing.
func TestElicitAnnasKey_SkippedBranches(t *testing.T) {
	cases := []struct {
		name string
		in   annasProbeInput
		why  string
	}{
		{"no opt-in", annasProbeInput{MD5: annasMemberBook.MD5}, "the keyless IPFS path already works, so an unrequested prompt is a nag"},
		{"no md5", annasProbeInput{AnnasMember: true}, "the member tier is a book path; there is nothing to fetch without an md5"},
		{"server has a key", annasProbeInput{MD5: annasMemberBook.MD5, AnnasMember: true, ConfiguredKey: "CONFIGURED"}, "the configured key already covers the request"},
		{"other source pinned", annasProbeInput{MD5: annasMemberBook.MD5, AnnasMember: true, Source: "libgen"}, "the per-call key can never reach a non-annas source"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			session := newAnnasProbeSession(t, acceptHandler(map[string]any{"key": "SECRET123"}))
			if got := callAprobe(t, session, tc.in); got != "" {
				t.Errorf("%s: expected no prompt and \"\", got %q", tc.why, got)
			}
		})
	}
}

// TestElicitAnnasKey_NoCapability covers the fallback path: a client that never
// advertised elicitation is not prompted, so the annas source stays keyless and
// resolves over IPFS exactly as it does today.
func TestElicitAnnasKey_NoCapability(t *testing.T) {
	session := newAnnasProbeSession(t, nil)
	if got := callAprobe(t, session, annasMemberBook); got != "" {
		t.Errorf("a client without the elicitation capability should yield \"\", got %q", got)
	}
}

// TestElicitAnnasKey_DeclineAndEmpty covers the two answers that must leave the
// download keyless: a declined prompt, and an accepted prompt with a blank key
// (the prompt itself offers "leave empty to download over IPFS instead").
func TestElicitAnnasKey_DeclineAndEmpty(t *testing.T) {
	declined := func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	if got := callAprobe(t, newAnnasProbeSession(t, declined), annasMemberBook); got != "" {
		t.Errorf("a declined prompt should yield \"\", got %q", got)
	}
	blank := acceptHandler(map[string]any{"key": "   "})
	if got := callAprobe(t, newAnnasProbeSession(t, blank), annasMemberBook); got != "" {
		t.Errorf("a blank key should yield \"\", got %q", got)
	}
}

// TestSearchNextStepsForbidsInventingResults verifies an empty search tells the
// model not to fill the gap. The recovery advice alone leaves the door open: a
// model that has been asked to find something and told only "try broadening" can
// still answer as if it had found it.
func TestSearchNextStepsForbidsInventingResults(t *testing.T) {
	joined := strings.ToLower(strings.Join(searchNextSteps(SearchOutput{Results: []libgen.Result{}}, false, config.ExtraSourcesAuto), "\n"))
	if !strings.Contains(joined, "do not") {
		t.Errorf("empty-search guidance must state plainly what not to do; got %q", joined)
	}
	if !strings.Contains(joined, "were not returned") && !strings.Contains(joined, "did not receive") {
		t.Errorf("empty-search guidance must name the thing not to invent; got %q", joined)
	}
}

// TestSearchNextStepsPinsTheSourceForEscalatedResults verifies an Anna's-origin
// result is told to download with source="annas". Without it the chain starts at
// libgen and burns its whole start-retry schedule on an md5 the catalog does not
// have: a live run measured 235 seconds for a download that takes seconds once the
// source is pinned.
func TestSearchNextStepsPinsTheSourceForEscalatedResults(t *testing.T) {
	const annasMD5 = "00dd2b0b58e81e3c6e7cb9e7b72dee23"
	escalated := strings.Join(searchNextSteps(SearchOutput{
		Results: []libgen.Result{{MD5: annasMD5, Origin: "annas"}},
		Page:    1,
	}, false, config.ExtraSourcesAuto), "\n")
	if !strings.Contains(escalated, `"source":"annas"`) {
		t.Errorf("an annas-origin result should be downloaded with the source pinned; got %q", escalated)
	}

	// A catalog result must not be pinned: the chain's ordinary order is right for it.
	catalog := strings.Join(searchNextSteps(SearchOutput{
		Results: []libgen.Result{{MD5: "0123456789abcdef0123456789abcdef", Origin: "libgen"}},
		Page:    1,
	}, false, config.ExtraSourcesAuto), "\n")
	if strings.Contains(catalog, `"source"`) {
		t.Errorf("a catalog result should not pin a source; got %q", catalog)
	}
}

// TestDetailsByDOIFallsBackToEnrichment verifies a DOI the catalog does not carry
// still answers with what is available. An open-access hit carries a DOI the
// catalog has never heard of — a live run caught a model taking a Crossref DOI to
// get_details, receiving a hard error, and spending a turn recovering, when the
// journal and citation metadata it had asked for was a keyless lookup away.
func TestDetailsByDOIFallsBackToEnrichment(t *testing.T) {
	crossref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"container-title":["Cell"],"is-referenced-by-count":42,
			"title":["Hallmarks of Cancer"],"published":{"date-parts":[[2011]]}}}`))
	}))
	t.Cleanup(crossref.Close)
	restore := discovery.SetBasesForTest(discovery.ProviderBases{Crossref: crossref.URL})
	t.Cleanup(restore)

	// The catalog answers every json.php lookup with an empty array: no record.
	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100,
		RetryAttempts: 1, EnrichEnabled: true, UnpaywallEmail: "test@example.com",
	}
	// The enrichment this asserts on is internal/libgen's, not discovery's, and it
	// reads its own base URLs: overriding discovery alone left the assertion running
	// against the live Crossref API, which answers a shared CI address differently
	// from a developer's machine. Both bases are pointed at the fixture, per the rule
	// SetBasesForTest states for its own — leaving one at its live default is what
	// makes a test reach the real service — even though only the DOI half is used.
	client := libgen.New(staticMirrors{srv.URL}, cfg, libgen.WithEnrichBaseURLs(crossref.URL, crossref.URL))
	handler := detailsHandler(client, cfg, nil)
	_, out, err := handler(context.Background(), nil, DetailsInput{DOI: "10.1016/j.cell.2011.02.013", Enrich: true})
	if err != nil {
		t.Fatalf("a DOI the catalog lacks should still answer from Crossref, got: %v", err)
	}
	if out.Enrichment == nil {
		t.Fatal("no enrichment returned; the fallback produced nothing useful")
	}
	if out.Enrichment.Crossref == nil || out.Enrichment.Crossref.ContainerTitle != "Cell" {
		t.Errorf("enrichment did not carry the Crossref journal: %+v", out.Enrichment)
	}
}

// TestEnrichKillSwitchCannotBeLifted verifies LIBGEN_MCP_ENRICH=false holds against
// a per-call enrich=true. It is documented as a deployment kill-switch, and a
// switch a caller can flip is not one — the same hole found in the extra-sources
// never mode and in the per-call credential paths.
func TestEnrichKillSwitchCannotBeLifted(t *testing.T) {
	crossref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"message":{"container-title":["Cell"],"is-referenced-by-count":1}}`))
	}))
	t.Cleanup(crossref.Close)
	restore := discovery.SetBasesForTest(discovery.ProviderBases{Crossref: crossref.URL})
	t.Cleanup(restore)

	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"1":{"md5":"87a4ebdaf21fa6cc70009a3dd63194ee","doi":"10.1/x"}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100,
		RetryAttempts: 1, EnrichEnabled: false, UnpaywallEmail: "test@example.com",
	}
	handler := detailsHandler(libgen.New(staticMirrors{srv.URL}, cfg), cfg, nil)
	_, out, err := handler(context.Background(), nil, DetailsInput{
		MD5: "87a4ebdaf21fa6cc70009a3dd63194ee", Enrich: true,
	})
	if err != nil {
		t.Fatalf("the lookup itself should still work: %v", err)
	}
	if out.Enrichment != nil {
		t.Errorf("enrichment was produced against a deployment that forbids it: %+v", out.Enrichment)
	}
}

// TestSingleValueFieldsSayTheyAreNotArrays verifies every string field on the
// search input warns it is not an array when array-valued fields sit beside it.
// A model sent extra_sources=["always"], having pattern-matched topics and
// search_in; order and order_mode already carried the warning, evidently for the
// same reason, and the field added later did not.
func TestSingleValueFieldsSayTheyAreNotArrays(t *testing.T) {
	schema, err := jsonschema.For[SearchInput](nil)
	if err != nil {
		t.Fatal(err)
	}
	var arrays []string
	for name, prop := range schema.Properties {
		if prop.Items != nil {
			arrays = append(arrays, name)
		}
	}
	// No arrays would mean nothing can be confused with one — and would also mean
	// this test has stopped testing anything, so it is a failure, not a skip.
	if len(arrays) == 0 {
		t.Fatal("no array-valued fields found; the schema shape changed and this check is now vacuous")
	}
	// query is free text: nobody sends a sentence as an array. Every other string
	// field carries a short token, which is exactly what gets mistaken for one of
	// the array-valued fields beside it.
	freeText := map[string]bool{"query": true}
	for name, prop := range schema.Properties {
		if prop.Items != nil || prop.Type != "string" || freeText[name] {
			continue
		}
		if !strings.Contains(strings.ToLower(prop.Description), "single value") {
			t.Errorf("%q is a token-valued string beside %v but never says it is not an array: %q",
				name, arrays, prop.Description)
		}
	}
}

// TestFieldErrorsNameTheField verifies an invalid argument is reported against the
// argument, not against something the caller never touched. The extra-sources mode
// error named LIBGEN_MCP_EXTRA_SOURCES even when the value came from the search
// call, sending a model to inspect an environment variable it had never set.
func TestFieldErrorsNameTheField(t *testing.T) {
	cfg := &config.Config{ExtraSources: config.ExtraSourcesAuto}
	_, err := resolveExtraMode(SearchInput{ExtraSources: "sometimes"}, cfg)
	if err == nil {
		t.Fatal("an unrecognized mode should be rejected")
	}
	if !strings.Contains(err.Error(), "extra_sources") {
		t.Errorf("error %q should name the argument the caller set", err)
	}
	if strings.Contains(err.Error(), "LIBGEN_MCP_") {
		t.Errorf("error %q points the caller at an environment variable it never set", err)
	}
}

// TestMergeCarriesFormatAndSizeFromAnnas verifies an escalated result keeps what
// Anna's said about the file. The merge builds a catalog-shaped result from a
// discovery hit, and dropping the format and size there would undo the parsing
// entirely — the caller would still be unable to compare an escalated result with
// a catalog one.
func TestMergeCarriesFormatAndSizeFromAnnas(t *testing.T) {
	out := SearchOutput{Results: []libgen.Result{}}
	mergeExtraHits(&out, []discovery.DiscoveryResult{{
		Origin: "annas", MD5: "00dd2b0b58e81e3c6e7cb9e7b72dee23",
		Title: "Some Book", Extension: "pdf", Size: "1.3MB",
	}})
	if len(out.Results) != 1 {
		t.Fatalf("expected the hit to merge into results, got %d", len(out.Results))
	}
	if got := out.Results[0]; got.Extension != "pdf" || got.Size != "1.3MB" {
		t.Errorf("merged result lost the file description: ext=%q size=%q", got.Extension, got.Size)
	}
}

// TestAnnasFallbackEnrichesByISBN verifies an Anna's record with an ISBN reaches
// the same keyless metadata a catalog record would. The fallback already returns
// what Anna's knows about the file; stopping there leaves a lookup on the table
// that costs nothing and that the caller explicitly asked for.
func TestAnnasFallbackEnrichesByISBN(t *testing.T) {
	openLibrary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"title":"Sejarah Indonesia","subjects":["History"],
			"description":"A survey.","covers":[12345]}`))
	}))
	t.Cleanup(openLibrary.Close)
	// The tools layer enriches through the libgen client, whose API roots are its
	// own; pointing discovery's at the stub would leave this hitting the live site.
	t.Cleanup(libgen.SetEnrichBasesForTest("", openLibrary.URL))

	page := mustReadFile(t, "../discovery/testdata/annas_md5_zlib.html")
	annas := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/md5/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(page)
	}))
	t.Cleanup(annas.Close)

	// The catalog knows nothing, so the Anna's fallback is the only route.
	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100,
		RetryAttempts: 1, EnrichEnabled: true, UnpaywallEmail: "test@example.com",
	}
	handler := detailsHandler(libgen.New(staticMirrors{srv.URL}, cfg), cfg, staticMirrors{annas.URL})
	_, out, err := handler(context.Background(), nil, DetailsInput{
		MD5: "00dd2b0b58e81e3c6e7cb9e7b72dee23", Enrich: true,
	})
	if err != nil {
		t.Fatalf("the Anna's fallback should have answered: %v", err)
	}
	if got := stringField(out.File, "origin"); got != "annas" {
		t.Fatalf("file.origin = %q, want annas", got)
	}
	if out.Enrichment == nil || out.Enrichment.OpenLibrary == nil {
		t.Fatalf("the record carries an ISBN but no OpenLibrary metadata came back: %+v", out.Enrichment)
	}
}

// TestSearchNextStepsSeparatesOpenAccessFromTheCatalog verifies the guidance says
// which results are open access and which are not. Asked for open-access papers, a
// model that received only OpenLibrary hits — a book catalog, carrying no DOI and
// no PDF — answered with articles from the catalog results instead, listing
// Sci-Hub links under an "Open-Access Papers" heading. Nothing in the response had
// told it those are different things.
func TestSearchNextStepsSeparatesOpenAccessFromTheCatalog(t *testing.T) {
	joined := strings.ToLower(strings.Join(searchNextSteps(SearchOutput{
		Results: []libgen.Result{{MD5: "0123456789abcdef0123456789abcdef", Origin: "libgen"}},
		OpenAccess: []discovery.DiscoveryResult{
			{Origin: "openlibrary", Title: "A Book", ISBN: "9780000000001"},
		},
		Page: 1,
	}, true, config.ExtraSourcesAuto), "\n"))
	if !strings.Contains(joined, "open_access") {
		t.Errorf("guidance never names the open_access list; got %q", joined)
	}
	if !strings.Contains(joined, "not open access") {
		t.Errorf("guidance never says the catalog results are not open access; got %q", joined)
	}
}

// confirmWantedProbeOutput reports what wantConfirmation decided, so the
// decision can be asserted through a real session that genuinely does (or does
// not) advertise elicitation.
type confirmWantedProbeOutput struct {
	Wanted bool `json:"wanted"`
}

// runConfirmationWanted drives wantConfirmation inside a live MCP session.
// elicit selects whether the client advertises the elicitation capability, which
// is the one input that cannot be faked from outside a session.
func runConfirmationWanted(t *testing.T, elicit bool, cfg *config.Config, consent *downloadConsent, in DownloadInput, preRemember bool) bool {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "probe", Description: "reports wantConfirmation for tests"},
		func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, confirmWantedProbeOutput, error) {
			if preRemember {
				consent.remember(req.Session)
			}
			return nil, confirmWantedProbeOutput{Wanted: wantConfirmation(false, cfg, consent, req, in)}, nil
		})

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	var copts mcp.ClientOptions
	if elicit {
		copts.ElicitationHandler = func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		}
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, &copts).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "probe", Arguments: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out confirmWantedProbeOutput
	if uerr := json.Unmarshal(raw, &out); uerr != nil {
		t.Fatal(uerr)
	}
	return out.Wanted
}

// TestConfirmationWanted covers every way the download prompt can be switched
// off, and the one case where it must still appear. The three opt-outs are
// independent: each alone is enough.
func TestConfirmationWanted(t *testing.T) {
	asking := &config.Config{ConfirmDownloads: true}
	silent := &config.Config{ConfirmDownloads: false}

	for _, tc := range []struct {
		name        string
		elicit      bool
		cfg         *config.Config
		in          DownloadInput
		preRemember bool
		want        bool
	}{
		{"default: a capable client is asked", true, asking, DownloadInput{}, false, true},
		{"env var off silences it", true, silent, DownloadInput{}, false, false},
		{"this session already opted out", true, asking, DownloadInput{}, true, false},
		{"a client that cannot be asked is never prompted", false, asking, DownloadInput{}, false, false},
		{"opt-outs combine without conflicting", true, silent, DownloadInput{}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runConfirmationWanted(t, tc.elicit, tc.cfg, &downloadConsent{}, tc.in, tc.preRemember)
			if got != tc.want {
				t.Fatalf("wantConfirmation = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestConfirmationWanted_NilConfigStillAsks pins the defensive branch: a missing
// config must not be read as "the operator disabled confirmations".
func TestConfirmationWanted_NilConfigStillAsks(t *testing.T) {
	if !runConfirmationWanted(t, true, nil, &downloadConsent{}, DownloadInput{}, false) {
		t.Fatal("a nil config must fall back to asking, not to silence")
	}
}

// TestSearchNextSteps_EmptyResultsPointBeyondTheCatalog covers the recovery a
// zero-result search used to omit. The advice has to depend on whether the extra
// searchers already ran: suggesting extra_sources="always" after it just ran and
// found nothing sends the model to repeat a query that cannot succeed.
//
// It also has to depend on whether they CAN run. Under a deployment policy of
// never they never do, so extrasRan is false forever and the escalation advice used
// to be handed out on every empty search — for an argument the server then
// discarded, which returned the same advice again. The last case is the guard on
// that loop.
func TestSearchNextSteps_EmptyResultsPointBeyondTheCatalog(t *testing.T) {
	for _, tc := range []struct {
		name       string
		extrasRan  bool
		policy     config.ExtraSourcesMode
		wantSubstr string
		notWant    string
	}{
		{"extras not consulted", false, config.ExtraSourcesAuto, `extra_sources="always"`, "also returned nothing"},
		{"extras already ran", true, config.ExtraSourcesAuto, "also returned nothing", `extra_sources="always"`},
		{"policy forbids them", false, config.ExtraSourcesNever, "restricts search to the Library Genesis catalog", "Retry with"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := searchNextSteps(SearchOutput{}, tc.extrasRan, tc.policy)
			joined := strings.Join(steps, "\n")
			if !strings.Contains(joined, tc.wantSubstr) {
				t.Fatalf("guidance missing %q:\n%s", tc.wantSubstr, joined)
			}
			if strings.Contains(joined, tc.notWant) {
				t.Fatalf("guidance should not contain %q here:\n%s", tc.notWant, joined)
			}
			// The anti-hallucination guardrail must survive on every path.
			if !strings.Contains(joined, "do not present titles") {
				t.Fatalf("the do-not-invent-results guardrail was dropped:\n%s", joined)
			}
		})
	}
}

// TestSearchTool_NeverPolicyDoesNotAdviseAnIgnoredArgument is the end-to-end guard
// on the loop, and on the wiring that causes it: the deployment policy has to reach
// the guidance builder, not just the escalation decision.
//
// Under LIBGEN_MCP_EXTRA_SOURCES=never an empty search used to recommend
// extra_sources="always"; resolveExtraMode discards that argument under this
// policy, so the retry returned the same empty result and the same recommendation.
// A live run survived it only because the model gave up after the second attempt.
func TestSearchTool_NeverPolicyDoesNotAdviseAnIgnoredArgument(t *testing.T) {
	emptyHTML, err := os.ReadFile("../libgen/testdata/search_empty.html")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, _ *http.Request) { w.Write(emptyHTML) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100,
		RetryAttempts: 1, ExtraSources: config.ExtraSourcesNever,
	}
	session := newDownloadSession(t, cfg, staticMirrors{srv.URL})

	// Ask for the escalation explicitly: the policy overrides it, so the guidance
	// must not turn round and recommend it again.
	res, cerr := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "nothingmatches", "extra_sources": "always"},
	})
	if cerr != nil {
		t.Fatal(cerr)
	}
	if res.IsError {
		t.Fatalf("empty search returned a tool error: %v", res.Content)
	}
	text := contentText(res)
	if strings.Contains(text, `extra_sources="always"`) {
		t.Errorf("a never-policy deployment must not recommend an argument it ignores:\n%s", text)
	}
	if !strings.Contains(text, "restricts search to the Library Genesis catalog") {
		t.Errorf("guidance should say the deployment restricts the search:\n%s", text)
	}
}

// TestSearchNextSteps_ExtrasRanButFoundNothing covers the branch that fires when
// the beyond-catalog searchers ran alongside catalog results and returned
// nothing. The guidance matters: without it a model can present a catalog hit as
// though the wider open-access search had endorsed it.
func TestSearchNextSteps_ExtrasRanButFoundNothing(t *testing.T) {
	out := SearchOutput{Results: []libgen.Result{{MD5: "d41d8cd98f00b204e9800998ecf8427e"}}}
	joined := strings.Join(searchNextSteps(out, true, config.ExtraSourcesAuto), "\n")
	if !strings.Contains(joined, "extra searchers returned nothing") {
		t.Fatalf("missing the empty-extras guidance:\n%s", joined)
	}
	if !strings.Contains(joined, "not open access") {
		t.Fatalf("missing the do-not-claim-open-access warning:\n%s", joined)
	}
}

// TestSearchTool_RejectsAnUnknownExtraSourcesMode pins the validation path: a
// bad extra_sources value must fail the call outright rather than silently
// falling back to a default, which would answer a different question than the
// one asked.
func TestSearchTool_RejectsAnUnknownExtraSourcesMode(t *testing.T) {
	cfg := confirmConfig(t)
	session := newConfirmSession(t, cfg, staticMirrors{"http://127.0.0.1:0"}, nil)
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "x", "extra_sources": "sometimes"},
	})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatalf("an unknown extra_sources mode must be rejected, got res=%+v err=%v", res, err)
	}
}

// TestDownloadToolAsksForTheEmailItLacks is the guard for the failure that made
// the SDK upgrade dangerous. Every helper here collapses "could not ask" into
// its fall-back answer, so a server that has lost the ability to ask the user
// anything still builds, still passes its tests, and still downloads — it just
// silently stops asking, and nobody finds out until a user notices a prompt that
// never appears. This drives the REAL download tool and asserts the question
// reaches the client: a DOI download against a server with no contact email
// configured must come back asking for one.
func TestDownloadToolAsksForTheEmailItLacks(t *testing.T) {
	cfg := &config.Config{
		DownloadDir: t.TempDir(), Timeout: 5 * time.Second,
		RateRPS: 1000, RateBurst: 100, RetryAttempts: 1,
		// No contact email, and no save confirmation: the email is then the only
		// question this call has to ask, and nothing touches the network before it.
		UnpaywallEmail: "", ConfirmDownloads: false,
		// unpaywall is the only enabled source, and without a contact email it is
		// not in the chain at all — so a server that has stopped asking fails here
		// offline and fast, instead of quietly downloading the article from
		// somewhere else and leaving the lost prompt invisible.
		Sources: []string{"unpaywall"},
	}
	client := libgen.New(staticMirrors{"http://127.0.0.1:0"}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	// The client advertises elicitation (so the server may ask) but answers no
	// round trip automatically, so the question itself is observable.
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, &mcp.ClientOptions{
		ElicitationHandler: acceptHandler(map[string]any{"email": "reader@example.com"}),
		MultiRoundTrip:     &mcp.MultiRoundTripOptions{Disabled: true},
	})
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "download",
		Arguments: map[string]any{"doi": "10.1371/journal.pmed.0020124"},
	})
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	if !res.NeedsInput() {
		t.Fatalf("download must ask for the contact email it has none of; got %+v", res)
	}
	if _, ok := res.InputRequests["unpaywall_email"]; !ok {
		t.Errorf("the question is not the contact email: %+v", res.InputRequests)
	}

	// The answered call is deliberately not driven here: fulfilling it would run
	// a real DOI download, and this suite stays offline. That the answer reaches
	// the handler is covered by TestInputRound_AsksThroughTheResult, and end to
	// end by the gated e2e and eval suites.
}

// TestNoParamHeaderAnnotations pins a deliberate omission: no tool argument
// carries an SEP-2243 `x-mcp-header` annotation.
//
// It is tempting to put one on md5 — it addresses exactly one file, so it looks
// like the routable key of this surface. Measured against the real transport,
// the annotation is a mirroring *contract*, not a hint: on a protocol-2026-07-28
// tools/call the server answers -32020 when the argument arrives without its
// Mcp-Param-* header. Two consequences sink it here. A browser-based client
// cannot send the header at all — dynamically named headers cannot be
// allow-listed for credentialed CORS, which every MCP SDK documents as a known
// limitation — so download and get_details by md5 become uncallable from one.
// And a client only learns the annotation from tools/list, so one calling
// straight from a persisted catalog is rejected too.
//
// That buys nothing: no gateway fronts this server. See
// docs/decisions/2026-07-31-no-param-header-routing.md.
func TestNoParamHeaderAnnotations(t *testing.T) {
	session := newSession(t)
	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		t.Run(tool.Name, func(t *testing.T) {
			data, mErr := json.Marshal(tool.InputSchema)
			if mErr != nil {
				t.Fatal(mErr)
			}
			if strings.Contains(string(data), "x-mcp-header") {
				t.Errorf("%s carries an x-mcp-header annotation; see this test's doc comment for why it must not", tool.Name)
			}
		})
	}
}

// TestNoInputSchemaCarriesATopLevelCombinator is the unit half of the rule
// [noTopLevelCombinators] states: no tool's input schema may carry oneOf, anyOf
// or allOf at its root.
//
// It is asserted per builder rather than only over a real tools/list, because a
// builder is where one gets added: the three this repository shipped were each
// written directly onto the schema a builder had just inferred. The audit gate
// covers the other direction, over the surface as a client receives it.
//
// The test that stood here asserted the opposite, branch by branch. It was not
// wrong about JSON Schema — it was pinning a shape the Anthropic Messages API
// refuses outright, with a 400 that takes down every tool in the request, and no
// test here could see that because nothing in this package talks to an API.
func TestNoInputSchemaCarriesATopLevelCombinator(t *testing.T) {
	schemas := map[string]*jsonschema.Schema{
		"download":    downloadInputSchema([]string{"libgen"}, contractSaves),
		"get_details": detailsInputSchema(),
		"read local":  readInputSchema([]string{"libgen"}, false),
		"read remote": readInputSchema([]string{"libgen"}, true),
		"search":      searchInputSchema(),
	}
	for name, schema := range schemas {
		t.Run(name, func(t *testing.T) {
			if schema == nil {
				t.Fatalf("%s input schema = nil", name)
			}
			if schema.OneOf != nil {
				t.Errorf("oneOf = %v, want none: the Messages API refuses a top-level combinator", schema.OneOf)
			}
			if schema.AnyOf != nil {
				t.Errorf("anyOf = %v, want none: the Messages API refuses a top-level combinator", schema.AnyOf)
			}
			if schema.AllOf != nil {
				t.Errorf("allOf = %v, want none: the Messages API refuses a top-level combinator", schema.AllOf)
			}
		})
	}
}

// TestInputExamplesValidateAgainstTheirSchemas holds every tool's `examples`
// to the schema it sits in, on each shape a deployment can give that schema.
//
// An example is a call the server is telling the model to make. One the schema
// rejects teaches a call that fails, and it would fail quietly: nothing else
// reads the keyword until a model copies it. The shapes differ in ways an
// example could trip over — a remote read has no path, and the source enum is
// whatever this deployment runs — so each is checked, not just the default.
func TestInputExamplesValidateAgainstTheirSchemas(t *testing.T) {
	schemas := map[string]*jsonschema.Schema{
		"download saving":      downloadInputSchema([]string{"libgen"}, contractSaves),
		"download remote":      downloadInputSchema([]string{"libgen"}, contractRemote),
		"download no fetch":    downloadInputSchema([]string{"libgen"}, contractNoFetch),
		"get_details":          detailsInputSchema(),
		"read local":           readInputSchema([]string{"libgen"}, false),
		"read remote":          readInputSchema([]string{"libgen"}, true),
		"search":               searchInputSchema(),
		"read, one source":     readInputSchema([]string{"unpaywall"}, true),
		"download, one source": downloadInputSchema([]string{"unpaywall"}, contractSaves),
	}
	for name, schema := range schemas {
		t.Run(name, func(t *testing.T) {
			if schema == nil {
				t.Fatalf("%s input schema = nil", name)
			}
			if len(schema.Examples) != 1 {
				t.Fatalf("examples = %v, want exactly one canonical call", schema.Examples)
			}
			resolved, err := schema.Resolve(nil)
			if err != nil {
				t.Fatalf("resolving the schema: %v", err)
			}
			if vErr := resolved.Validate(schema.Examples[0]); vErr != nil {
				t.Errorf("example %v does not validate against its own schema: %v", schema.Examples[0], vErr)
			}
		})
	}

	t.Run("a nil schema stays nil", func(t *testing.T) {
		if got := withExample(nil, searchExample); got != nil {
			t.Errorf("withExample(nil) = %v, want nil", got)
		}
	})
}

// TestNoTopLevelCombinatorsClearsAllThree drives the helper directly, including
// the nil it is allowed to be handed — every builder returns nil when inference
// of its static struct fails, and the helper sits on that return path.
func TestNoTopLevelCombinatorsClearsAllThree(t *testing.T) {
	if got := noTopLevelCombinators(nil); got != nil {
		t.Errorf("noTopLevelCombinators(nil) = %v, want nil", got)
	}
	branch := []*jsonschema.Schema{{Required: []string{"md5"}}}
	schema := &jsonschema.Schema{
		Type:  "object",
		OneOf: branch,
		AnyOf: branch,
		AllOf: branch,
	}
	got := noTopLevelCombinators(schema)
	if got.OneOf != nil || got.AnyOf != nil || got.AllOf != nil {
		t.Errorf("combinators survived: oneOf=%v anyOf=%v allOf=%v", got.OneOf, got.AnyOf, got.AllOf)
	}
	// Nothing else may be touched: the helper is a scalpel, not a rebuild.
	if got.Type != "object" {
		t.Errorf("Type = %q, want it untouched", got.Type)
	}
}

// TestReadOffersPathLocallyAndNotRemotely keeps the half of the removed test
// that was about this server rather than about JSON Schema: a remote deployment
// rejects any call that sets path, so the property is gone rather than merely
// unlisted.
func TestReadOffersPathLocallyAndNotRemotely(t *testing.T) {
	local := readInputSchema([]string{"libgen"}, false)
	if local == nil {
		t.Fatal("readInputSchema(local) = nil")
	}
	if local.Properties["path"] == nil {
		t.Error("local schema lost the path property")
	}

	remote := readInputSchema([]string{"libgen"}, true)
	if remote == nil {
		t.Fatal("readInputSchema(remote) = nil")
	}
	if remote.Properties["path"] != nil {
		t.Error("remote schema still offers path, which validateReadInput rejects whenever it is set")
	}
}

// TestDetailsObjectEnumMatchesItsValidator asserts get_details advertises the
// object values its handler actually accepts.
//
// object names a closed set — edition or file — that used to live only in the
// tool's prose, leaving a model free to invent a third value and learn it was
// wrong from an error. Pinning the enum only helps if the schema and the switch
// in detailsByID stay the same list, which is what this checks from both ends.
func TestDetailsObjectEnumMatchesItsValidator(t *testing.T) {
	schema := detailsInputSchema()
	if schema == nil {
		t.Fatal("detailsInputSchema() = nil")
	}
	object := schema.Properties["object"]
	if object == nil {
		t.Fatal("schema has no object property")
	}
	got := make([]string, len(object.Enum))
	for i, v := range object.Enum {
		got[i], _ = v.(string)
	}
	if want := detailsObjectNames(); !slices.Equal(got, want) {
		t.Errorf("object enum = %v, want %v", got, want)
	}

	// The enum is only worth pinning if it matches what the handler will
	// actually accept, so drive the handler with every advertised value and
	// with one it does not advertise. The context is already canceled, so a
	// value that clears the switch fails on the lookup instead — which is
	// the point: the only error this asserts on is the validation one.
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{}, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, name := range object.Enum {
		value, _ := name.(string)
		if _, err := detailsByID(ctx, client, value, "1"); err != nil &&
			strings.Contains(err.Error(), "object must be") {
			t.Errorf("handler rejects advertised object %q: %v", value, err)
		}
	}
	// Omitting the argument must keep working: the schema leaves it optional
	// and the handler reads an absent value as the default.
	if _, err := detailsByID(ctx, client, "", "1"); err != nil &&
		strings.Contains(err.Error(), "object must be") {
		t.Errorf("handler rejects an omitted object: %v", err)
	}
	if _, err := detailsByID(ctx, client, "chapter", "1"); err == nil ||
		!strings.Contains(err.Error(), "object must be") {
		t.Errorf("handler accepted an object the schema does not advertise: err = %v", err)
	}
}

// TestReadOnlyToolsDeclareIdempotent asserts every read-only tool also declares
// idempotentHint over a real listing: a pure read re-run with the same
// arguments has no additional effect, and a client may gate retries on either
// hint independently, so declaring one without the other made the surface's
// only writing tool look safer to repeat than its reads.
func TestReadOnlyToolsDeclareIdempotent(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	client := libgen.New(staticMirrors{}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)

	st, ct := mcp.NewInMemoryTransports()
	if _, err := server.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	seen := 0
	for tool, err := range session.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		seen++
		if tool.Annotations == nil {
			t.Errorf("%s: no annotations", tool.Name)
			continue
		}
		if !tool.Annotations.IdempotentHint {
			t.Errorf("%s: idempotentHint = false, want true", tool.Name)
		}
	}
	if seen != 4 {
		t.Errorf("listed %d tools, want 4", seen)
	}
}

// TestDetailsHandlerEnforcesExactlyOneIdentifier covers the runtime half of the
// rule get_details' schema declares.
//
// The oneOf pinned in TestIdentifierGroupsMatchTheirValidators states the rule
// to a client; this asserts the handler actually imposes it, which is what a
// client that ignores the schema — or sends whitespace the schema counts as
// present — runs into. Declaring a constraint and enforcing it are two
// different things, and only one of them was being tested.
func TestDetailsHandlerEnforcesExactlyOneIdentifier(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	handler := detailsHandler(emptyJSONClient(t), cfg, nil)

	cases := []struct {
		name string
		in   DetailsInput
	}{
		{name: "no identifier at all", in: DetailsInput{}},
		// Whitespace is absence to both sides: countKeys trims, and the
		// schema's branches demand a non-blank value.
		{name: "only whitespace", in: DetailsInput{MD5: "   "}},
		{name: "whitespace in every field", in: DetailsInput{MD5: " ", ID: "\t", DOI: "  "}},
		{name: "md5 and doi", in: DetailsInput{MD5: "00dd2b0b58e81e3c6e7cb9e7b72dee23", DOI: "10.1/x"}},
		{name: "md5 and id", in: DetailsInput{MD5: "00dd2b0b58e81e3c6e7cb9e7b72dee23", ID: "42"}},
		{name: "id and doi", in: DetailsInput{ID: "42", DOI: "10.1/x"}},
		{name: "all three", in: DetailsInput{MD5: "00dd2b0b58e81e3c6e7cb9e7b72dee23", ID: "42", DOI: "10.1/x"}},
		{name: "doi and citation", in: DetailsInput{DOI: "10.1/x", Citation: "Cohen J. A power primer. 1992"}},
		{name: "md5 and citation", in: DetailsInput{MD5: "00dd2b0b58e81e3c6e7cb9e7b72dee23", Citation: "Cohen J. A power primer"}},
		{name: "whitespace citation", in: DetailsInput{Citation: " \n "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := handler(t.Context(), nil, tc.in)
			if err == nil {
				t.Fatalf("handler accepted %+v; the schema says exactly one", tc.in)
			}
			if !strings.Contains(err.Error(), "exactly one of md5, id, doi or citation") {
				t.Errorf("error = %q, want it to state the rule", err)
			}
		})
	}
}

// TestDetailsHandlerAgreesWithItsSchemaOnBlanks pins the input where the two
// used to disagree, in the direction that matters.
//
// The schema's oneOf demands a non-blank value per branch, so
// {md5:"   ", doi:"10.…"} matches exactly the doi branch and validates. The
// handler used to reject it: countKeys trimmed and counted one identifier, then
// the md5 arm compared against "" and took it anyway, failing on the format of
// a value the caller never meant to send. A schema that accepts what the handler
// refuses is the same defect as prose that promises what the code does not.
func TestDetailsHandlerAgreesWithItsSchemaOnBlanks(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	handler := detailsHandler(emptyJSONClient(t), cfg, nil)

	_, _, err := handler(t.Context(), nil, DetailsInput{MD5: "   ", DOI: "10.1371/journal.pone.0173664"})
	if err != nil && strings.Contains(err.Error(), "md5 must be") {
		t.Fatalf("a blank md5 beside a usable doi was judged as an md5: %v", err)
	}
	// Reaching the DOI path is the assertion; whether the lookup succeeds
	// against a stub client is not what this test is about.
	if err != nil && strings.Contains(err.Error(), "exactly one") {
		t.Errorf("a blank md5 counted as an identifier: %v", err)
	}
}

// withActionTimeout sets the process-wide cap for one test and puts it back.
func withActionTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	previous := toolutil.ActionTimeout()
	t.Cleanup(func() { toolutil.SetActionTimeout(previous) })
	toolutil.SetActionTimeout(d)
}

// timeoutIn and timeoutOut are the empty argument and result types the probe
// handlers below use; the cap has nothing to do with what a tool carries.
type (
	timeoutIn  struct{}
	timeoutOut struct{}
)

// TestWithRecoveryHandsTheHandlerTheBoundedContext is the assertion the wiring
// can fail silently without.
//
// withRecovery derives a bounded context and must pass THAT one on. Passing the
// original compiles, runs, meters the call and bounds nothing at all — there is
// no error, no warning and no test failure anywhere else, because every other
// assertion about this wrapper is about panics and metrics. So the probe handler
// reads its own ctx.Deadline() and reports what it was given.
func TestWithRecoveryHandsTheHandlerTheBoundedContext(t *testing.T) {
	withActionTimeout(t, time.Hour)

	var (
		sawDeadline bool
		remaining   time.Duration
	)
	handler := mcp.ToolHandlerFor[timeoutIn, timeoutOut](
		func(ctx context.Context, _ *mcp.CallToolRequest, _ timeoutIn) (*mcp.CallToolResult, timeoutOut, error) {
			deadline, ok := ctx.Deadline()
			sawDeadline = ok
			if ok {
				remaining = time.Until(deadline)
			}
			return &mcp.CallToolResult{}, timeoutOut{}, nil
		},
	)

	if _, _, err := withRecovery("probe", handler)(t.Context(), nil, timeoutIn{}); err != nil {
		t.Fatalf("the probe handler failed: %v", err)
	}
	if !sawDeadline {
		t.Fatal("the handler received a context with no deadline; withRecovery derived one and passed the original on")
	}
	if remaining <= 0 || remaining > time.Hour {
		t.Errorf("the handler's deadline is %v away, want within the configured hour", remaining)
	}
}

// TestWithRecoveryLeavesTheContextAloneWhenTheCapIsOff covers the deployment
// that turned it off: the handler must get the caller's context unchanged, not
// one with an invented bound.
func TestWithRecoveryLeavesTheContextAloneWhenTheCapIsOff(t *testing.T) {
	withActionTimeout(t, 0)

	var sawDeadline bool
	handler := mcp.ToolHandlerFor[timeoutIn, timeoutOut](
		func(ctx context.Context, _ *mcp.CallToolRequest, _ timeoutIn) (*mcp.CallToolResult, timeoutOut, error) {
			_, sawDeadline = ctx.Deadline()
			return &mcp.CallToolResult{}, timeoutOut{}, nil
		},
	)

	if _, _, err := withRecovery("probe", handler)(t.Context(), nil, timeoutIn{}); err != nil {
		t.Fatalf("the probe handler failed: %v", err)
	}
	if sawDeadline {
		t.Error("a deadline was imposed although the cap is disabled")
	}
}

// TestASlowHandlerIsCancelledAndTheCallReturns is the behavior a held slot is
// released by.
//
// The handler waits on its own context rather than sleeping a fixed time, so
// what is measured is the cancellation reaching it — a sleep would pass on a
// wrapper that bounded nothing, as long as the sleep was shorter than the test.
func TestASlowHandlerIsCancelledAndTheCallReturns(t *testing.T) {
	withActionTimeout(t, 20*time.Millisecond)

	var cause error
	handler := mcp.ToolHandlerFor[timeoutIn, timeoutOut](
		func(ctx context.Context, _ *mcp.CallToolRequest, _ timeoutIn) (*mcp.CallToolResult, timeoutOut, error) {
			select {
			case <-ctx.Done():
				cause = ctx.Err()
				return nil, timeoutOut{}, ctx.Err()
			case <-time.After(30 * time.Second):
				return &mcp.CallToolResult{}, timeoutOut{}, nil
			}
		},
	)

	start := time.Now()
	_, _, err := withRecovery("probe", handler)(t.Context(), nil, timeoutIn{})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("the call returned no error, so the handler ran to completion")
	}
	if cause != context.DeadlineExceeded {
		t.Errorf("the handler saw %v, want the deadline so it can tell this from a client hanging up", cause)
	}
	if elapsed > 5*time.Second {
		t.Errorf("the call took %v; the cap did not end it", elapsed)
	}
}

// TestAFastHandlerIsUntouched is the negative that keeps the cap from being a
// cure worse than the disease.
func TestAFastHandlerIsUntouched(t *testing.T) {
	withActionTimeout(t, time.Hour)

	handler := mcp.ToolHandlerFor[timeoutIn, timeoutOut](
		func(context.Context, *mcp.CallToolRequest, timeoutIn) (*mcp.CallToolResult, timeoutOut, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, timeoutOut{}, nil
		},
	)

	result, _, err := withRecovery("probe", handler)(t.Context(), nil, timeoutIn{})
	if err != nil {
		t.Fatalf("a call well inside the cap failed: %v", err)
	}
	if result == nil || len(result.Content) == 0 {
		t.Error("the result was lost on the way back through the wrapper")
	}
}

// unpaywallModelLocalPart is the local part of the address the test's client
// answers the elicitation prompt with. It appears nowhere else in the tree, and it
// is the local part rather than the whole address because the endpoint builds its
// query with url.QueryEscape: the "@" arrives as "%40", so a search for the
// address as written would find nothing whether or not the address leaked.
const (
	unpaywallModelLocalPart = "m41lCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
	unpaywallModelSentinel  = unpaywallModelLocalPart + "@example.test"
)

// TestDownloadFailureDocumentDoesNotLeakTheElicitedSecret drives the whole tool
// call and reads what the model is handed, which is the sink the source-level tests
// in internal/libgen cannot see.
//
// Nothing shorter discriminates. downloadFailure performs no redaction of its own —
// it fences the error text and writes it — so a test that hands it a hand-built
// error passes before the fix and after it whichever error it hands over. What has
// to be exercised is the whole path: a caller answers the prompt, the secret
// reaches the endpoint's query string, the endpoint is unreachable, and net/http
// reports the failure as a *url.Error carrying the whole URL.
//
// The secret arrives the way a real caller's does, through the elicitation prompt,
// which is the door that stays open to anyone on the hosted endpoint. Unpaywall is
// the per-call secret this can be driven with offline: its base URL is a
// constructor option, so the request can be aimed at a closed local port. The
// Anna's key takes the identical path through the identical helper, and its own
// source and log legs are pinned in internal/libgen.
func TestDownloadFailureDocumentDoesNotLeakTheElicitedSecret(t *testing.T) {
	cfg := &config.Config{
		DownloadDir:   t.TempDir(),
		Timeout:       2 * time.Second,
		RateRPS:       1000,
		RateBurst:     100,
		RetryAttempts: 1,
		// The chain is narrowed to the one source this drives, so no other source
		// reaches for a real host. The tool call itself must leave `source` unset:
		// elicitUnpaywallEmail refuses to ask a dead-end question when a source is
		// pinned, because the per-call email only takes effect for an unnamed one.
		Sources: []string{"unpaywall"},
	}
	// Port 1 is reserved and closed, so the dial is refused immediately and the
	// resulting *net.OpError names a host and a port but no query string.
	client := libgen.New(staticMirrors{"http://127.0.0.1:1"}, cfg,
		libgen.WithUnpaywallBaseURL("http://127.0.0.1:1"))

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	Register(server, client, cfg)

	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"},
		// "email" is the schema field elicitUnpaywallEmail asks under;
		// "unpaywall_email" is the request's own id, not what the result is keyed by.
		&mcp.ClientOptions{ElicitationHandler: acceptHandler(map[string]any{"email": unpaywallModelSentinel})})
	session, err := mcpClient.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "download",
		Arguments: map[string]any{
			"doi":          "10.1000/redaction",
			"resolve_only": true,
		},
	})
	if err != nil {
		t.Fatalf("the tool call itself failed, so no document was produced: %v", err)
	}
	if !res.IsError {
		t.Fatal("the only source points at a closed port, so the download must fail and render a failure document")
	}

	document := renderedText(t, res)
	if !strings.Contains(document, "Download failed") {
		t.Fatalf("this is not the failure document the test means to read:\n%s", document)
	}
	// The premise: without this the test would pass against any tree, because a
	// document that never reached Unpaywall carries no secret to leak.
	if !strings.Contains(document, "unpaywall") {
		t.Fatalf("the elicited email never reached the Unpaywall request, so this pins nothing:\n%s", document)
	}
	if strings.Contains(document, unpaywallModelLocalPart) {
		t.Errorf("the document handed to the model carries the caller's contact address:\n%s", document)
	}
}

// renderedText joins every text block of a tool result, which is what a client
// shows and therefore what the model reads.
func renderedText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// bodyCountingMirror builds a libgen-style mirror (search → ads.php → get.php →
// CDN) that counts every request for a file BODY separately from the light
// requests a resolve makes, so a test can assert the exact property this change
// is about: the server may talk to the mirror, but must not pull the file.
func bodyCountingMirror(t *testing.T, payload []byte, bodyHits *atomic.Int32) *httptest.Server {
	t.Helper()
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	wantMD5 := hex.EncodeToString(sum[:])
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/ads.php", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<html><a href="get.php?md5=%s&key=TESTKEY123">GET</a></html>`, wantMD5)
	})
	mux.HandleFunc("/get.php", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/cdn/file", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/cdn/file", func(w http.ResponseWriter, _ *http.Request) {
		bodyHits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="book.pdf"`)
		w.Write(payload)
	})
	// index.php answers the catalog search, so a no-fetch server can still be
	// asked for one and the test can prove that call fetched no file either.
	mux.HandleFunc("/index.php", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<html><body><table><tr><th>Title</th></tr></table></body></html>`)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// noFetchSession registers the four tools with the given options against a mirror
// that counts body fetches, and returns the connected client session, the mirror,
// the md5 of the file it serves and the download directory.
// registerRestoringLocalAccess calls Register and puts the process-wide
// local-access setting back afterwards.
//
// Register decides it from its options — `pathguard.SetLocalAccess(!remote)` —
// which is right for a server but is a side effect on a package global inside a
// test binary: a test that registers a remote deployment leaves every test that
// runs after it looking like one, and a local-path read then fails for a reason
// that has nothing to do with the test. It only shows up under -shuffle, which
// is exactly the kind of order dependence that is invisible until it is not.
func registerRestoringLocalAccess(t *testing.T, server *mcp.Server, client *libgen.Client, cfg *config.Config, opts ...RegisterOption) {
	t.Helper()
	previous := pathguard.LocalAccessAllowed()
	t.Cleanup(func() { pathguard.SetLocalAccess(previous) })
	Register(server, client, cfg, opts...)
}

func noFetchSession(t *testing.T, bodyHits *atomic.Int32, opts ...RegisterOption) (session *mcp.ClientSession, srv *httptest.Server, fileMD5, dir string) {
	t.Helper()
	payload := []byte("%PDF-1.4 the server must not fetch this")
	srv = bodyCountingMirror(t, payload, bodyHits)
	sum := md5.Sum(payload) //nolint:gosec // integrity digest, not a security primitive.
	fileMD5 = hex.EncodeToString(sum[:])

	dir = t.TempDir()
	cfg := &config.Config{
		DownloadDir: dir, Timeout: 5 * time.Second,
		RateRPS: 1000, RateBurst: 100, RetryAttempts: 1,
		ReadMaxChars: 6000, ReadDefaultPages: 5,
		ReadCacheBytes: 1 << 20, ReadCacheTTL: time.Minute,
		// The stub catalog answers every search with no results, which under the
		// default policy would escalate to the real open-access providers. This
		// test is about what the server fetches, so it stays on the fixture.
		ExtraSources: config.ExtraSourcesNever,
	}
	client := libgen.New(staticMirrors{srv.URL}, cfg)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	registerRestoringLocalAccess(t, server, client, cfg, opts...)
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session, srv, fileMD5, dir
}

// toolNames lists the tools a session advertises.
func toolNames(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tl := range listed.Tools {
		names = append(names, tl.Name)
	}
	return names
}

// TestNoServerFetchPullsNoFileBody is the regression guard for the whole change:
// on a remote deployment that has not enabled server-side fetching, no call to
// the advertised surface may pull a file's body. It drives every tool the server
// offers and asserts the mirror's CDN was never asked for the file, because the
// happy path — download returning a link — keeps working either way, so nothing
// else would notice the day this regresses.
func TestNoServerFetchPullsNoFileBody(t *testing.T) {
	var bodyHits atomic.Int32
	session, srv, fileMD5, dir := noFetchSession(t, &bodyHits, WithRemoteDownloads(), WithoutServerFetch())
	ctx := context.Background()

	calls := []struct {
		tool string
		args map[string]any
	}{
		{"search", map[string]any{"query": "chemistry"}},
		{"get_details", map[string]any{"md5": fileMD5}},
		{"download", map[string]any{"md5": fileMD5}},
		// resolve_only=false is the argument that would ask for a saved file;
		// a no-fetch server must still answer with a link, not with bytes.
		{"download", map[string]any{"md5": fileMD5, "resolve_only": false}},
	}
	for _, call := range calls {
		// Errors are fine here (a stub mirror answers little); fetching is not.
		if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: call.tool, Arguments: call.args}); err != nil {
			t.Logf("%s returned %v (acceptable; the assertion is about fetching)", call.tool, err)
		}
	}

	if got := bodyHits.Load(); got != 0 {
		t.Errorf("the server fetched a file body %d time(s) from %s, want 0", got, srv.URL)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the server wrote %d file(s) to disk, want 0", len(entries))
	}
}

// TestNoServerFetchHidesRead asserts read is absent from tools/list rather than
// present and failing. A tool a model can see is a tool it will call, so leaving
// it listed would spend a turn per attempt to return the same refusal.
func TestNoServerFetchHidesRead(t *testing.T) {
	var bodyHits atomic.Int32
	session, _, fileMD5, _ := noFetchSession(t, &bodyHits, WithRemoteDownloads(), WithoutServerFetch())
	ctx := context.Background()

	names := toolNames(t, session)
	for _, name := range names {
		if name == "read" {
			t.Fatalf("read is advertised on a no-fetch server; tools = %v", names)
		}
	}
	// The three that do not pull a body stay, so the surface is trimmed, not gutted.
	for _, want := range []string{"search", "get_details", "download"} {
		t.Run(want, func(t *testing.T) {
			if !contains(names, want) {
				t.Errorf("%s is missing; tools = %v", want, names)
			}
		})
	}

	// And the unadvertised tool is genuinely unreachable, not merely unlisted.
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read", Arguments: map[string]any{"md5": fileMD5}})
	if err == nil && (res == nil || !res.IsError) {
		t.Errorf("calling the unlisted read tool succeeded: %+v", res)
	}
	if got := bodyHits.Load(); got != 0 {
		t.Errorf("a call to the unlisted read tool fetched %d body/bodies, want 0", got)
	}
}

// TestNoServerFetchForcesDownloadLinks asserts the option's second effect: a
// server that may not fetch bodies returns a link even when it is local, since
// saving to disk is a fetch like any other.
func TestNoServerFetchForcesDownloadLinks(t *testing.T) {
	var bodyHits atomic.Int32
	// No WithRemoteDownloads: this is a LOCAL server whose operator turned
	// fetching off.
	session, _, fileMD5, dir := noFetchSession(t, &bodyHits, WithoutServerFetch())
	ctx := context.Background()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "download", Arguments: map[string]any{"md5": fileMD5}})
	if err != nil || res.IsError {
		t.Fatalf("CallTool: err=%v result=%+v", err, res)
	}
	var out DownloadOutput
	data, merr := json.Marshal(res.StructuredContent)
	if merr != nil {
		t.Fatal(merr)
	}
	if uerr := json.Unmarshal(data, &out); uerr != nil {
		t.Fatal(uerr)
	}
	if out.Resolved == nil {
		t.Fatalf("download saved a file instead of resolving a link; got %s", data)
	}
	if out.Path != "" {
		t.Errorf("download reported a saved path %q on a no-fetch server", out.Path)
	}
	if bodyHits.Load() != 0 {
		t.Errorf("download fetched the body %d time(s), want 0", bodyHits.Load())
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("download wrote %d file(s) to disk, want 0", len(entries))
	}
}

// TestRemoteServerFetchOptInKeepsRead asserts the opt-in direction: an operator
// who allows fetching on a remote deployment gets read back, still without the
// path argument, which a remote server could never resolve on the client's disk.
func TestRemoteServerFetchOptInKeepsRead(t *testing.T) {
	var bodyHits atomic.Int32
	session, _, _, _ := noFetchSession(t, &bodyHits, WithRemoteDownloads())

	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var read *mcp.Tool
	for _, tl := range listed.Tools {
		if tl.Name == "read" {
			read = tl
		}
	}
	if read == nil {
		t.Fatal("read is missing from a remote server that allows fetching")
	}
	// The listed schema arrives as wire JSON, so it is read the way a client
	// reads it rather than through the Go type that produced it.
	schema, ok := read.InputSchema.(map[string]any)
	if !ok {
		t.Fatalf("read InputSchema = %T, want a JSON object", read.InputSchema)
	}
	props, _ := schema["properties"].(map[string]any)
	if _, has := props["path"]; has {
		t.Error("read still offers path on a remote server")
	}
}

// TestNoServerFetchDownloadDescriptionExplainsItself asserts the download tool
// still tells a model what it will get, since on a no-fetch local server the
// link-only behavior would otherwise contradict the description.
func TestNoServerFetchDownloadDescriptionExplainsItself(t *testing.T) {
	var bodyHits atomic.Int32
	session, _, _, _ := noFetchSession(t, &bodyHits, WithoutServerFetch())

	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range listed.Tools {
		if tl.Name != "download" {
			continue
		}
		if !strings.Contains(tl.Description, "link") {
			t.Errorf("download description does not mention returning a link:\n%s", tl.Description)
		}
		if tl.Annotations == nil || tl.Annotations.DestructiveHint == nil || *tl.Annotations.DestructiveHint {
			t.Error("download should not be destructive on a server that writes no files")
		}
		return
	}
	t.Fatal("download is missing")
}

// contains reports whether names holds want.
func contains(names []string, want string) bool { return slices.Contains(names, want) }

// TestLinkOnlyResolveOnlyDescriptionIsHonest asserts the one argument a model
// sets to choose between the two behaviors does not describe the behavior this
// deployment cannot honor. On a link-only server `resolve_only: false` does not
// save to disk, so a schema that says it does is telling the model to expect a
// file it will never get — the same defect the tool's own description was fixed
// for, one field lower down.
func TestLinkOnlyResolveOnlyDescriptionIsHonest(t *testing.T) {
	var bodyHits atomic.Int32
	session, _, _, _ := noFetchSession(t, &bodyHits, WithoutServerFetch())

	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range listed.Tools {
		if tl.Name != "download" {
			continue
		}
		schema, ok := tl.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("download InputSchema = %T, want a JSON object", tl.InputSchema)
		}
		props, _ := schema["properties"].(map[string]any)
		field, _ := props["resolve_only"].(map[string]any)
		desc, _ := field["description"].(string)
		if desc == "" {
			t.Fatal("resolve_only has no description")
		}
		if strings.Contains(desc, "saves to the server's disk") {
			t.Errorf("a link-only server must not say resolve_only=false saves to disk; got:\n%s", desc)
		}
		if !strings.Contains(desc, "always") {
			t.Errorf("resolve_only should say a link is always returned here; got:\n%s", desc)
		}
		return
	}
	t.Fatal("download is missing")
}

// TestSavingServerKeepsTheResolveOnlyContrast is the other half: where the
// server does save files, the argument must still say so, since that is the
// choice it exists to offer.
func TestSavingServerKeepsTheResolveOnlyContrast(t *testing.T) {
	var bodyHits atomic.Int32
	session, _, _, _ := noFetchSession(t, &bodyHits)

	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range listed.Tools {
		if tl.Name != "download" {
			continue
		}
		schema, _ := tl.InputSchema.(map[string]any)
		props, _ := schema["properties"].(map[string]any)
		field, _ := props["resolve_only"].(map[string]any)
		desc, _ := field["description"].(string)
		if !strings.Contains(desc, "saves to the server's disk") {
			t.Errorf("a saving server should keep the default-saves wording; got:\n%s", desc)
		}
		return
	}
	t.Fatal("download is missing")
}

// TestEveryContentBlockCarriesItsAudience walks this package's own syntax and
// holds every content block it constructs to the annotation rule.
//
// It reads the source rather than a result, because the alternative is calling
// the tools, and every one of them reaches a mirror. A composite literal is
// where a block is written, so a new one is the thing to catch — and the
// failure it catches is silent: a block with no annotation states no audience,
// so a client deciding what to show a person and a model deciding what to read
// both guess, and nothing anywhere reports it.
//
// internal/prompts is deliberately not covered. A prompt message carries a
// Role of its own, which is the audience for a prompt, and annotating the
// content inside a user-role message would state the same thing twice.
func TestEveryContentBlockCarriesItsAudience(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the package directory: %v", err)
	}

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		t.Run(name, func(t *testing.T) {
			file, parseErr := parser.ParseFile(fset, name, nil, 0)
			if parseErr != nil {
				t.Fatalf("parse %s: %v", name, parseErr)
			}
			for _, at := range unannotatedContent(file) {
				t.Errorf("%s: this mcp.TextContent sets no Annotations, so it states no audience", fset.Position(at).String())
			}
		})
	}
}

// unannotatedContent lists the positions of the mcp.TextContent literals in a
// file that do not set Annotations.
func unannotatedContent(file *ast.File) []token.Pos {
	var found []token.Pos
	ast.Inspect(file, func(node ast.Node) bool {
		lit, ok := node.(*ast.CompositeLit)
		if !ok || !isTextContent(lit.Type) {
			return true
		}
		for _, elt := range lit.Elts {
			kv, isKV := elt.(*ast.KeyValueExpr)
			if !isKV {
				continue
			}
			if key, isIdent := kv.Key.(*ast.Ident); isIdent && key.Name == "Annotations" {
				return true
			}
		}
		found = append(found, lit.Pos())
		return true
	})
	return found
}

// isTextContent reports whether a composite literal's type is mcp.TextContent.
func isTextContent(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "TextContent" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "mcp"
}

// TestMarkdownResult_AnnotatesForBothAudiences verifies the shared constructor
// states what the rule says: the rendering is for the person who reads it and
// for the model that acts on its caveats.
func TestMarkdownResult_AnnotatesForBothAudiences(t *testing.T) {
	result := markdownResult("# A result")
	if len(result.Content) != 1 {
		t.Fatalf("markdownResult() wrote %d content blocks, want one", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("markdownResult() wrote %T, want *mcp.TextContent", result.Content[0])
	}
	if text.Annotations == nil {
		t.Fatal("the block carries no Annotations")
	}
	got := fmt.Sprint(text.Annotations.Audience)
	if got != "[user assistant]" {
		t.Errorf("audience = %s, want both", got)
	}
}

// TestBothAudiences_IsANewValueEachTime pins why it is a function: one shared
// instance would be one slice every result aliases, and a mutation through any
// of them would change every other result's annotation.
func TestBothAudiences_IsANewValueEachTime(t *testing.T) {
	first, second := bothAudiences(), bothAudiences()
	if first == second {
		t.Fatal("bothAudiences() returned the same pointer twice")
	}
	first.Audience[0] = "nobody"
	if second.Audience[0] != "user" {
		t.Errorf("mutating one annotation changed another: %v", second.Audience)
	}
}

// Crossref works-search answers for the citation tests: one where the right
// work leads by far, and one where two works of the same title are too close
// to call, as a real search for a reprinted paper answers.
const (
	citationSearchClear = `{"message":{"items":[
		{"DOI":"10.1037/0033-2909.112.1.155","score":50.9,"title":["A power primer."],"author":[{"given":"Jacob","family":"Cohen"}],"issued":{"date-parts":[[1992]]},"container-title":["Psychological Bulletin"]},
		{"DOI":"10.1/other","score":27.7,"title":["Statistical Power Analysis"]}]}}`
	citationSearchTied = `{"message":{"items":[
		{"DOI":"10.1017/cbo9780511809477.002","score":86.8,"title":["Judgment under uncertainty: Heuristics | biases"],"author":[{"given":"Amos","family":"Tversky"}],"issued":{"date-parts":[[1982]]},"container-title":["Judgment under Uncertainty"]},
		{"DOI":"10.1126/science.185.4157.1124","score":86.0,"title":["Judgment under Uncertainty: Heuristics and Biases"],"issued":{"date-parts":[[1974]]}}]}}`
)

// citationServer stands in for the catalog and Crossref at once: the catalog
// knows no DOI, the works search answers with search, and a work lookup
// answers with a record unless missingWork is set.
func citationServer(t *testing.T, search string, missingWork bool) (*libgen.Client, *config.Config) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) })
	mux.HandleFunc("/works", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(search)) })
	mux.HandleFunc("/works/", func(w http.ResponseWriter, _ *http.Request) {
		if missingWork {
			http.NotFound(w, nil)
			return
		}
		_, _ = w.Write([]byte(`{"message":{"title":["A power primer."],"container-title":["Psychological Bulletin"]}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := &config.Config{
		DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100,
		RetryAttempts: 1, EnrichEnabled: true,
	}
	return libgen.New(staticMirrors{srv.URL}, cfg, libgen.WithEnrichBaseURLs(srv.URL, srv.URL)), cfg
}

// TestDetailsByCitation_Resolved continues a clearly matched citation exactly
// as a lookup by its DOI, and says which DOI it was matched to before anything
// else, in the structured output and in the Markdown alike.
func TestDetailsByCitation_Resolved(t *testing.T) {
	client, cfg := citationServer(t, citationSearchClear, false)
	res, out, err := detailsHandler(client, cfg, nil)(t.Context(), nil,
		DetailsInput{Citation: "  Cohen J. A power primer. Psychol Bull. 1992;112(1):155-159. "})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if out.CitationMatch == nil || !out.CitationMatch.IsResolved() || out.CitationMatch.DOI != "10.1037/0033-2909.112.1.155" {
		t.Fatalf("citation_match = %+v", out.CitationMatch)
	}
	if got := stringField(out.File, "doi"); got != "10.1037/0033-2909.112.1.155" {
		t.Errorf("record doi = %q, want the resolved one", got)
	}
	if len(out.NextSteps) == 0 || !strings.Contains(out.NextSteps[0], "resolved through Crossref to doi 10.1037/0033-2909.112.1.155") {
		t.Errorf("first next step = %q", out.NextSteps)
	}
	md := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(md, "**Citation resolved to doi (via Crossref)**: `10.1037/0033-2909.112.1.155`") {
		t.Errorf("markdown lacks the resolved DOI row:\n%s", md)
	}
}

// TestDetailsByCitation_Unresolved answers a citation no candidate clearly
// matches with the candidates and no record, never with the leader.
func TestDetailsByCitation_Unresolved(t *testing.T) {
	client, cfg := citationServer(t, citationSearchTied, false)
	res, out, err := detailsHandler(client, cfg, nil)(t.Context(), nil,
		DetailsInput{Citation: "Tversky A, Kahneman D. Judgment under uncertainty: heuristics and biases. Science 1974"})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if out.File != nil || out.Edition != nil || out.Citations != nil {
		t.Errorf("an unresolved citation returned a record: %+v", out)
	}
	m := out.CitationMatch
	if m == nil || m.IsResolved() || m.DOI != "" || len(m.Candidates) != 2 {
		t.Fatalf("citation_match = %+v", m)
	}
	if !strings.Contains(out.NextSteps[0], `{"doi":"10.1017/cbo9780511809477.002"}`) {
		t.Errorf("next steps = %q", out.NextSteps)
	}
	md := res.Content[0].(*mcp.TextContent).Text
	for _, want := range []string{
		"## Citation not resolved",
		"| 1 | Judgment under uncertainty: Heuristics \\| biases | Amos Tversky | 1982 |",
		"`10.1126/science.185.4157.1124`",
	} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(md, want) {
				t.Errorf("markdown lacks %q:\n%s", want, md)
			}
		})
	}
}

// TestDetailsByCitation_Refusals covers every way a citation lookup is turned
// away: a deployment with Crossref off, a reference too long to be one, a
// registry that does not answer, and a resolved DOI nothing has a record of.
func TestDetailsByCitation_Refusals(t *testing.T) {
	tests := []struct {
		name        string
		search      string
		missingWork bool
		enrichOff   bool
		citation    string
		want        string
	}{
		{name: "crossref turned off", search: citationSearchClear, enrichOff: true, citation: "Cohen J. A power primer", want: "LIBGEN_MCP_ENRICH=false"},
		{name: "too long", search: citationSearchClear, citation: strings.Repeat("a", libgen.CitationMaxRunes+1), want: "most accepted is 1000"},
		{name: "registry garbled", search: "<html>", citation: "Cohen J. A power primer", want: "resolve citation"},
		{name: "no record of the resolved doi", search: citationSearchClear, missingWork: true, citation: "Cohen J. A power primer", want: "resolved to doi 10.1037/0033-2909.112.1.155"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, cfg := citationServer(t, tc.search, tc.missingWork)
			cfg.EnrichEnabled = !tc.enrichOff
			_, _, err := detailsHandler(client, cfg, nil)(t.Context(), nil, DetailsInput{Citation: tc.citation})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// TestCiteStyles accepts the advertised styles in any case, drops repeats in
// the order asked, and refuses anything else by name.
func TestCiteStyles(t *testing.T) {
	got, err := citeStyles([]string{" APA", "vancouver", "apa", "csl-json"})
	if err != nil || strings.Join(got, ",") != "apa,vancouver,csl-json" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err = citeStyles([]string{"apa", "turabian"}); err == nil || !strings.Contains(err.Error(), `"turabian"`) {
		t.Errorf("err = %v", err)
	}
}

// TestDetailsHandler_RegistryDOIWithStyles drives a DataCite DOI end to end:
// the catalog and Crossref know nothing of it, doi.org serves its CSL-JSON
// record and the requested style, and the result says which path made each.
func TestDetailsHandler_RegistryDOIWithStyles(t *testing.T) {
	csl, err := os.ReadFile("testdata/csl_datacite.json")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/json.php", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) })
	mux.HandleFunc("/works/", func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) })
	mux.HandleFunc("/10.5061/dryad.8515", func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Accept") {
		case "application/vnd.citationstyles.csl+json":
			_, _ = w.Write(csl)
		case "text/x-bibliography; style=apa":
			w.Header().Set("Content-Type", "text/x-bibliography; charset=utf-8")
			_, _ = w.Write([]byte("Ollomo, B. (2011). <i>Data from: A new malaria agent | in African hominids.</i> Dryad."))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: 5 * time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1, EnrichEnabled: true}
	client := libgen.New(staticMirrors{srv.URL}, cfg, libgen.WithEnrichBaseURLs(srv.URL, srv.URL))

	res, out, err := detailsHandler(client, cfg, nil)(t.Context(), nil,
		DetailsInput{DOI: "10.5061/dryad.8515", CiteAs: []string{"apa", "ieee"}})
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if stringField(out.File, "origin") != "doi.org" || !strings.HasPrefix(stringField(out.File, "title"), "Data from") {
		t.Fatalf("file = %+v", out.File)
	}
	f := out.Citations.Formatted
	if len(f) != 2 || f[0].Source != "doi.org" || f[1].Source != "local" {
		t.Fatalf("formatted = %+v", f)
	}
	if f[0].Text != "Ollomo, B. (2011). Data from: A new malaria agent | in African hominids. Dryad." {
		t.Errorf("apa = %q", f[0].Text)
	}
	md := res.Content[0].(*mcp.TextContent).Text
	for _, want := range []string{
		"### Citation (apa, formatted by the registry via doi.org)",
		"### Citation (ieee, built from the record's fields)",
		"```text\nOllomo, B. (2011).",
	} {
		t.Run(want, func(t *testing.T) {
			if !strings.Contains(md, want) {
				t.Errorf("markdown lacks %q:\n%s", want, md)
			}
		})
	}
}

// TestDetailsHandler_UnknownStyleRefusedFirst refuses a bad cite_as before
// any lookup is made.
func TestDetailsHandler_UnknownStyleRefusedFirst(t *testing.T) {
	cfg := &config.Config{DownloadDir: t.TempDir(), Timeout: time.Second, RateRPS: 1000, RateBurst: 100, RetryAttempts: 1}
	_, _, err := detailsHandler(emptyJSONClient(t), cfg, nil)(t.Context(), nil,
		DetailsInput{DOI: "10.1/x", CiteAs: []string{"bluebook"}})
	if err == nil || !strings.Contains(err.Error(), "cite_as") {
		t.Errorf("err = %v", err)
	}
}

// TestDetailsFromRegistry_Nothing keeps the catalog's own error when the
// registry has no record either.
func TestDetailsFromRegistry_Nothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) }))
	t.Cleanup(srv.Close)
	client, _ := clientWithCrossref(t, srv.URL)
	catalogErr := errors.New("no record for doi")
	if _, err := detailsFromRegistry(t.Context(), client, "10.1/x", catalogErr); !errors.Is(err, catalogErr) {
		t.Errorf("err = %v", err)
	}
}

// TestUnresolvedCitationSteps covers the empty answer, which has no candidate
// to name in the next call.
func TestUnresolvedCitationSteps(t *testing.T) {
	steps := unresolvedCitationSteps(&libgen.CitationMatch{Status: libgen.CitationUnresolved})
	if len(steps) != 1 || !strings.Contains(steps[0], "found nothing") {
		t.Errorf("steps = %q", steps)
	}
	if got := citationResolvedSteps(nil); got != nil {
		t.Errorf("a lookup not by citation got steps %q", got)
	}
}

// TestSearchHandler_RefusesABadYearRange checks a year range that cannot be
// searched is refused before anything is fetched: the handler is built with no
// catalog client at all, so reaching one would panic.
func TestSearchHandler_RefusesABadYearRange(t *testing.T) {
	cfg := &config.Config{ExtraSources: config.ExtraSourcesAlways}
	handler := searchHandler(nil, cfg, nil)
	cases := []struct {
		name    string
		in      SearchInput
		wantErr string
	}{
		{name: "reversed", in: SearchInput{Query: "q", YearFrom: 2020, YearTo: 2010}, wantErr: "year_from (2020) is after year_to (2010)"},
		{name: "too early", in: SearchInput{Query: "q", YearFrom: 12}, wantErr: "year_from must be a year between"},
		{name: "too late", in: SearchInput{Query: "q", YearTo: 30000}, wantErr: "year_to must be a year between"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := handler(context.Background(), nil, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("handler error = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestSearchHandler_FiltersTheCatalogPageByYear runs the handler against the
// catalog fixture twice, unbounded and then from a year inside the fixture's
// spread, and checks the bounded page is the unbounded one minus exactly the
// records the range excludes, with that number reported and the catalog's own
// counts left as they were.
func TestSearchHandler_FiltersTheCatalogPageByYear(t *testing.T) {
	searchHTML := mustReadFile(t, "../libgen/testdata/search_books.html")
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(searchHTML)
	}))
	t.Cleanup(catalog.Close)
	cfg := &config.Config{
		DownloadDir: t.TempDir(), Timeout: 10 * time.Second, RateRPS: 1000, RateBurst: 100,
		RetryAttempts: 1, ExtraSources: config.ExtraSourcesNever,
	}
	handler := searchHandler(libgen.New(staticMirrors{catalog.URL}, cfg), cfg, nil)

	_, all, err := handler(context.Background(), nil, SearchInput{Query: "golang"})
	if err != nil {
		t.Fatalf("unbounded search: %v", err)
	}
	var years []int
	for _, r := range all.Results {
		if y, ok := discovery.ParseYear(r.Year); ok {
			years = append(years, y)
		}
	}
	if len(years) < 2 || slices.Min(years) == slices.Max(years) {
		t.Fatalf("the fixture needs records from at least two years, got %v", years)
	}
	from := slices.Max(years)
	wantKept := 0
	for _, y := range years {
		if y >= from {
			wantKept++
		}
	}

	_, bounded, err := handler(context.Background(), nil, SearchInput{Query: "golang", YearFrom: from})
	if err != nil {
		t.Fatalf("bounded search: %v", err)
	}
	if len(bounded.Results) != wantKept || bounded.YearFiltered != len(all.Results)-wantKept {
		t.Errorf("kept %d and reported %d filtered, want %d kept of %d", len(bounded.Results), bounded.YearFiltered, wantKept, len(all.Results))
	}
	if bounded.TotalFiles != all.TotalFiles || bounded.HasMore != all.HasMore {
		t.Errorf("the catalog's counts moved: total %q has_more %v, want %q %v", bounded.TotalFiles, bounded.HasMore, all.TotalFiles, all.HasMore)
	}
	if !strings.Contains(strings.Join(bounded.NextSteps, " "), "left out") {
		t.Errorf("next steps do not explain the filter: %v", bounded.NextSteps)
	}
}

// TestKeepCatalogYears covers the catalog filter on its own: a zero range keeps
// the page untouched, and a bounded one drops out-of-range and undated records and
// counts them.
func TestKeepCatalogYears(t *testing.T) {
	page := []libgen.Result{{Title: "a", Year: "2001"}, {Title: "b", Year: "2015"}, {Title: "c"}}
	cases := []struct {
		name        string
		years       discovery.YearRange
		wantTitles  string
		wantDropped int
	}{
		{name: "zero range", years: discovery.YearRange{}, wantTitles: "a,b,c"},
		{name: "from 2010", years: discovery.YearRange{From: 2010}, wantTitles: "b", wantDropped: 2},
		{name: "up to 2010", years: discovery.YearRange{To: 2010}, wantTitles: "a", wantDropped: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kept, dropped := keepCatalogYears(page, tc.years)
			var titles []string
			for _, r := range kept {
				titles = append(titles, r.Title)
			}
			if got := strings.Join(titles, ","); got != tc.wantTitles || dropped != tc.wantDropped {
				t.Errorf("kept %q dropped %d, want %q and %d", got, dropped, tc.wantTitles, tc.wantDropped)
			}
		})
	}
}

// TestSearchNextSteps_OpenAccessOnlyIsNotAnEmptySearch pins the shape of a rescued
// search: the catalog list is empty and the open-access list is not, which must
// be answered with open-access guidance and never with "nothing was found".
func TestSearchNextSteps_OpenAccessOnlyIsNotAnEmptySearch(t *testing.T) {
	out := SearchOutput{OpenAccess: []discovery.DiscoveryResult{{Origin: "openalex", DOI: "10.1/x", OpenAccess: true}}}
	joined := strings.Join(searchNextSteps(out, true, config.ExtraSourcesAuto), " ")
	for _, banned := range []string{"No matches", "nothing was found", "also returned nothing"} {
		t.Run(banned, func(t *testing.T) {
			if strings.Contains(joined, banned) {
				t.Errorf("steps for an open-access-only result say %q: %s", banned, joined)
			}
		})
	}
	if !strings.Contains(joined, "open_access") {
		t.Errorf("steps do not point at the open_access list: %s", joined)
	}
}

// TestYearFilterStep checks the step appears only when the range left something
// out, and offers the next page only when one may exist.
func TestYearFilterStep(t *testing.T) {
	cases := []struct {
		name     string
		out      SearchOutput
		want     string
		wantNext bool
	}{
		{name: "nothing left out", out: SearchOutput{}, want: ""},
		{name: "left out on a full page", out: SearchOutput{YearFiltered: 3, HasMore: true, Page: 2}, want: "left out 3", wantNext: true},
		{name: "left out on the last page", out: SearchOutput{YearFiltered: 1, Page: 1}, want: "left out 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := yearFilterStep(tc.out)
			if tc.want == "" {
				if got != "" {
					t.Errorf("yearFilterStep() = %q, want nothing", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) || strings.Contains(got, "Request page 3") != tc.wantNext {
				t.Errorf("yearFilterStep() = %q", got)
			}
		})
	}
}

// TestSearchNextSteps_RangeEmptiedCatalogRescued checks a catalog page the year
// range emptied, rescued by open-access hits, is described as having no match in
// the range rather than no match at all.
func TestSearchNextSteps_RangeEmptiedCatalogRescued(t *testing.T) {
	out := SearchOutput{YearFiltered: 5, OpenAccess: []discovery.DiscoveryResult{{Origin: "arxiv", PDFURL: "https://arxiv.org/pdf/1"}}}
	joined := strings.Join(searchNextSteps(out, true, config.ExtraSourcesAuto), " ")
	if !strings.Contains(joined, "no match in the year range") {
		t.Errorf("steps = %s", joined)
	}
}

// TestEmptySearchVerdictStep checks a range-emptied page with more pages points
// at the next page instead of telling the user nothing was found.
func TestEmptySearchVerdictStep(t *testing.T) {
	cases := []struct {
		name string
		out  SearchOutput
		want string
	}{
		{name: "range emptied a full page", out: SearchOutput{YearFiltered: 25, HasMore: true, Page: 1}, want: "request page 2"},
		{name: "range emptied the last page", out: SearchOutput{YearFiltered: 3, Page: 4}, want: "Tell the user nothing was found"},
		{name: "no range", out: SearchOutput{HasMore: true}, want: "Tell the user nothing was found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := emptySearchVerdictStep(tc.out); !strings.Contains(got, tc.want) {
				t.Errorf("emptySearchVerdictStep() = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

// TestEmptySearchSteps_YearFilterReplacesNoMatches checks that when the range is
// what emptied the page, the guidance says so instead of claiming no matches.
func TestEmptySearchSteps_YearFilterReplacesNoMatches(t *testing.T) {
	joined := strings.Join(emptySearchSteps(SearchOutput{YearFiltered: 4}, false, config.ExtraSourcesAuto), " ")
	if strings.Contains(joined, "No matches") || !strings.Contains(joined, "left out 4") {
		t.Errorf("steps = %s", joined)
	}
}

// TestSearchInputSchema_BoundsTheYears checks both year arguments carry the range
// YearRange.Validate enforces, so a client can refuse a bad year before calling.
func TestSearchInputSchema_BoundsTheYears(t *testing.T) {
	schema := searchInputSchema()
	for _, name := range []string{"year_from", "year_to"} {
		t.Run(name, func(t *testing.T) {
			prop := schema.Properties[name]
			if prop == nil || prop.Minimum == nil || prop.Maximum == nil {
				t.Fatalf("%s has no bounds: %+v", name, prop)
			}
			if *prop.Minimum != discovery.MinYear || *prop.Maximum != discovery.MaxYear {
				t.Errorf("%s bounds = [%v, %v], want [%d, %d]", name, *prop.Minimum, *prop.Maximum, discovery.MinYear, discovery.MaxYear)
			}
		})
	}
	setIntegerRange(schema, "absent", 1, 2)
	if schema.Properties["absent"] != nil {
		t.Error("setIntegerRange invented a property")
	}
}
