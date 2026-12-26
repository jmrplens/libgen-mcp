package libgen

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/jmrplens/libgen-mcp/v2/internal/config"
	"github.com/jmrplens/libgen-mcp/v2/internal/netguard"
)

// httpClientOr returns c, or a guarded fallback when c is nil. Every source keeps
// its *http.Client optional so a zero-value source stays usable (tests construct
// them directly), and this is the one place that decision is written down.
//
// The fallback used to be http.DefaultClient, which has none of netguard's
// policy: no dialer refusing the loopback interface, the operator's LAN or a
// cloud metadata endpoint, and no redirect check bounding the chain or stripping
// credentials off-origin. Every source this server builds passes a client, so
// nothing reached it — but "no caller today" is the state a seam is in right up
// until it has one, and this one would have opened the whole SSRF class for
// whichever source forgot.
//
// Guarded rather than a panic: the comment above is the contract, a zero-value
// source is meant to stay usable, and a panic would trade a working default for
// a crash in the one case the fallback exists for. What makes the choice safe is
// that the client it returns is the same one a configured source gets.
func httpClientOr(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return fallbackClient()
}

// fallbackClient is the guarded client a source with no client of its own uses.
//
// It is built once: netguard.Client allocates a Transport per call, and a
// fallback that allocated one per request would pool no connections at all.
// Private destinations are refused, which is the safe default — a source that
// legitimately needs them is one built from configuration, and that source has a
// client of its own. Its timeout is the default a configured source's client
// carries: with none, a host that takes the request and never answers would hold
// the source until its caller gave up.
var fallbackClient = sync.OnceValue(func() *http.Client {
	return netguard.Client(config.Defaults().Timeout, false)
})

// pdfProbeSniff is how many leading bytes of a candidate URL are read to confirm
// it serves a PDF when the response Content-Type is inconclusive. It must stay at
// least as large as the "%PDF" marker, and it is also what the probe's Range
// request asks for: a shorter range would return fewer bytes than the marker needs
// and the magic-number check could never match.
const pdfProbeSniff = 8

// pdfProbeRange is the Range header the probe sends, covering exactly the
// pdfProbeSniff leading bytes the magic-number check reads.
var pdfProbeRange = "bytes=0-" + strconv.Itoa(pdfProbeSniff-1)

// probePDF reports whether candidate currently serves a PDF, using a cheap
// few-byte Range GET so the check does not pull the whole file. It accepts a
// 200/206 whose Content-Type names a PDF, or whose first bytes are the %PDF magic
// number. It carries only the shared User-Agent — never any Authorization — so it
// is safe to point at a file/CDN URL whose credentials must stay on the API host.
// A transport error, a non-2xx status, or a non-PDF body yields false so the caller
// can fall through. It is shared by the DOI sources that must confirm a resolved
// PDF endpoint is live before returning it (Europe PMC's dataset copy, CORE's
// often-stale download URLs).
//
// The requested range covers the whole marker on purpose: a server that honors
// Range returns exactly what was asked for, so a shorter request would leave the
// magic-number fallback unable to match and every endpoint that does not advertise
// a PDF Content-Type — an institutional fileserver answering with
// application/octet-stream, say — would be judged not a PDF.
func probePDF(ctx context.Context, httpClient *http.Client, candidate string) bool {
	httpClient = httpClientOr(httpClient)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate, http.NoBody)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", userAgent())
	req.Header.Set("Range", pdfProbeRange)
	// Go sends no Accept header of its own, and a content-negotiating host reads that
	// as a browser asking for a page: the Wayback Machine answers an Accept-less
	// request for an archived PDF with its HTML toolbar wrapper (200 text/html) and the
	// same request carrying Accept "*/*" with the raw %PDF bytes. Saying "any type"
	// explicitly is what a probe means, and it is what every other HTTP client sends.
	req.Header.Set("Accept", "*/*")
	resp, err := httpClient.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return false
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "pdf") {
		return true
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, pdfProbeSniff))
	return bytes.HasPrefix(head, []byte("%PDF"))
}

// jsonFetch performs the bounded, correctly-classified JSON GET that a keyless
// REST-backed source needs, so each such source states what it is calling rather
// than repeating the same twenty lines of request/status/decode handling.
//
// It is a value carrying the per-source constants (which client, which error
// prefix, how much body to read) with the per-call endpoint passed to get.
type jsonFetch struct {
	// client is the HTTP client to use. Nil selects the guarded fallback
	// ([fallbackClient]) rather than http.DefaultClient — an unguarded client
	// would take a source off the address policy every other one is on, which is
	// the opposite of what leaving this unset should mean.
	client *http.Client
	// source is the source's name, used as the error-message prefix the e2e
	// suite's failure classification anchors on.
	source string
	// subject names what is being looked up (an identifier, an item id), so a
	// failure says which lookup broke.
	subject string
	// maxBody bounds how many bytes of the response are read.
	maxBody int64
}

// get issues the GET and decodes the JSON body into out, classifying every failure
// with the taxonomy in sourceerr.go: a transport error or a transient status is the
// source being unavailable, while a decode failure stays untagged so a body we could
// not read never reads as a verdict on the item.
//
// Both failures are redacted: this helper is shared by every JSON-fetching source,
// so a source added later inherits the rule instead of having to remember it.
func (f jsonFetch) get(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return fmt.Errorf("%s: building request for %q: %w", f.source, f.subject, netguard.RedactTransportError(err))
	}
	req.Header.Set("User-Agent", userAgent())
	// Go sends no Accept header of its own, and a content-negotiating REST host can
	// read that as a browser asking for a page; both APIs behind this helper answer
	// HTML to such a request under some paths.
	req.Header.Set("Accept", "application/json")

	resp, err := httpClientOr(f.client).Do(req)
	if err != nil {
		return unavailable(fmt.Errorf("%s: requesting %q: %w", f.source, f.subject, netguard.RedactTransportError(err)))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return unavailableStatus(resp.StatusCode,
			fmt.Errorf("%s: %q returned HTTP %d", f.source, f.subject, resp.StatusCode))
	}
	if decErr := json.NewDecoder(io.LimitReader(resp.Body, f.maxBody)).Decode(out); decErr != nil {
		return fmt.Errorf("%s: decoding response for %q: %w", f.source, f.subject, decErr)
	}
	return nil
}

// Item is a download request expressed independently of any particular source: a
// file may be identified by its LibGen MD5, by a DOI, or by both, and carries
// optional bibliographic metadata used to build a human-readable filename. At
// least one identifier should be set; sources decide via Supports which items
// they can resolve.
type Item struct {
	// MD5 is the LibGen file digest, when the file is keyed by md5. Empty for
	// sources that key by other identifiers.
	MD5 string
	// DOI is the Digital Object Identifier, when the file is keyed by DOI (e.g.
	// Unpaywall or Sci-Hub). Empty when unknown.
	DOI string
	// ISBN identifies a book, in either its ten- or thirteen-character form and in
	// any spelling NormalizeISBN accepts. It is the key the open-access book
	// sources use (OAPEN's monograph catalog, and the Internet Archive via
	// OpenLibrary), which hold books by their publisher identifier rather than by a
	// shadow-library digest. Empty for md5- or DOI-keyed items.
	ISBN string
	// Source, when set, restricts the download to that single named source (one
	// of config.KnownSources). Empty means try the full configured source chain
	// in order with transparent failover.
	Source string
	// Email is an optional per-call Unpaywall contact email, supplied on demand;
	// it overrides the configured email for this item only and is never persisted.
	// When set on a DOI item, it can pull the Unpaywall source into the download
	// chain even if the server configured no email (see Client.withPerCallUnpaywall).
	Email string
	// AnnasKey is an optional per-call Anna's Archive account secret, supplied on
	// demand; it enables the member fast-download path for this item only and is
	// never persisted. When set on an md5 item, it can pull the Anna's source into
	// the download chain even if the server configured no key (see
	// Client.withPerCallAnnas).
	AnnasKey string
	// Meta carries bibliographic fields for naming; may be nil.
	Meta *FileMeta
}

// Resolved is the outcome of resolving an Item against a source: the concrete URL
// to stream, any extra request headers the source needs, whether the streamed
// bytes must be MD5-verified against Item.MD5, and a fallback file extension.
type Resolved struct {
	// FileURL is the direct URL the download pipeline streams from.
	FileURL string
	// Header carries extra request headers the source requires (e.g. a Referer);
	// nil when none are needed.
	Header http.Header
	// VerifyMD5 requests that the streamed bytes be hash-checked against Item.MD5.
	// Set only when the file is keyed by md5 (so the digest is meaningful).
	VerifyMD5 bool
	// Ext is a fallback file extension (without a leading dot) applied when the
	// chosen filename has none; empty to leave naming untouched.
	Ext string
	// Account, when non-nil, carries metered-account state the source observed
	// while resolving (currently only Anna's member quota). It is a by-product of
	// a resolve that already had to happen: the provider exposes this data only on
	// the download call itself, and that call consumes an allowance, so it is
	// never fetched just to report it. Nil whenever no account is involved.
	Account *AccountInfo
}

// AccountInfo reports a provider account's metered download allowance as observed
// during a resolve, so a caller can see how much of the quota remains. Fields the
// provider does not report stay zero.
//
// Naming caveat for Anna's Archive: the API's own field names say "per day" and
// "today", but the site describes the same counter as "fast downloads used (last
// 18 hours)" — a rolling window, not a calendar day. The provider's names are kept
// here so the mapping stays obvious, but callers should read the ceiling as
// "per rolling window" rather than "per midnight-to-midnight day".
type AccountInfo struct {
	// Source is the Name() of the source the allowance belongs to.
	Source string `json:"source" jsonschema:"account's source"`
	// DownloadsLeft is the remaining allowance for the current window.
	DownloadsLeft int `json:"downloads_left" jsonschema:"downloads left this window"`
	// DownloadsPerDay is the account's ceiling per rolling window.
	DownloadsPerDay int `json:"downloads_per_day" jsonschema:"per rolling window, not a day (Anna's: 18h)"`
	// DownloadsDoneToday is how much of the ceiling has been consumed.
	DownloadsDoneToday int `json:"downloads_done_today" jsonschema:"downloads used this window"`
}

// DownloadSource resolves an Item to a concrete, streamable URL. Implementations
// encapsulate the mirror- or provider-specific logic (link scraping, DOI lookup,
// …) so the shared download pipeline stays source-agnostic. Download tries each
// supporting source in order, advancing to the next when one fails.
type DownloadSource interface {
	// Name identifies the source in results and error messages.
	Name() string
	// Supports reports whether this source can resolve the given Item.
	Supports(it Item) bool
	// Resolve turns the Item into a Resolved (URL + streaming directives), or
	// returns an error so the caller can try the next source.
	//
	// That error should be classified with the taxonomy in sourceerr.go: wrap a
	// failure that shows the source itself to be unreachable (transport error,
	// timeout, 5xx/429) with unavailable, and a correct "I do not hold this item"
	// with notIndexed. The chain sets an unavailable source aside for a while
	// (see eligibleSources) and never penalizes a clean miss, so an untagged
	// failure only costs the chain that optimization — it is never wrong, just
	// less informed.
	Resolve(ctx context.Context, it Item) (Resolved, error)
}

// libgenSource is the default DownloadSource: it resolves an md5 through the
// LibGen link chain (ads.php → get.php → CDN) via the owning Client and requires
// MD5 verification of the streamed bytes. LibGen needs no extra request headers
// (fetchFile sets only the User-Agent), so Resolved.Header is left nil.
type libgenSource struct {
	c *Client
}

// Name identifies the LibGen source.
func (s libgenSource) Name() string { return "libgen" }

// Supports reports that LibGen can serve any md5-keyed item.
func (s libgenSource) Supports(it Item) bool { return it.MD5 != "" }

// Resolve obtains a fresh direct download URL for the item's md5 and marks the
// stream for MD5 verification. The mirror that served the link is recoverable
// from the returned FileURL's host, so it is not carried separately.
func (s libgenSource) Resolve(ctx context.Context, it Item) (Resolved, error) {
	fileURL, _, err := s.c.ResolveGetURL(ctx, it.MD5)
	if err != nil {
		return Resolved{}, err
	}
	return Resolved{FileURL: fileURL, VerifyMD5: true}, nil
}

// partialKey derives a stable identifier for an item's partial (.part) file and
// serialization lock, so an interrupted download can resume and concurrent
// downloads of the same target never corrupt each other. It is keyed by md5 when
// present (preserving the historical ".libgen-mcp-<md5>.part" path for LibGen),
// else by a hash of the DOI, else by a hash of the ISBN, else by a hash of the
// resolved FileURL. Every branch yields a filesystem-safe token.
//
// The ISBN branch is what makes an interrupted open-access book download resumable:
// those sources pick among several candidate copies, so the resolved URL can differ
// between attempts, and keying on it would strand the bytes already on disk under a
// path the retry never looks at.
func partialKey(it Item, r Resolved) string {
	switch {
	case it.MD5 != "":
		return it.MD5
	case it.DOI != "":
		return "doi-" + shortHash(it.DOI)
	case it.ISBN != "":
		return "isbn-" + shortHash(it.ISBN)
	default:
		return "url-" + shortHash(r.FileURL)
	}
}

// sanitizeForPart reduces a source name to a filesystem-safe token for embedding
// in a partial (.part) filename. Source names are known-safe lowercase constants
// ("libgen", "scihub", "unpaywall", "randombook"), so this is a light defensive
// pass: it keeps ASCII letters, digits and '-', mapping anything else to '_'.
func sanitizeForPart(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
			return r
		default:
			return '_'
		}
	}, name)
}

// shortHash returns a short, filesystem-safe hex token derived from s, used to
// build deterministic partial paths for non-md5 items.
func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// escapeDOIPath percent-encodes a DOI for safe placement in a URL path while
// keeping its slashes literal. The DOI-keyed APIs (Unpaywall, Sci-Hub) key their
// records by the unescaped DOI, so the "/" separators must reach them raw; but a
// DOI may legitimately contain other URL-reserved characters (e.g. '#', '?', a
// space) that would otherwise be parsed as a fragment or query and corrupt the
// request. Each "/"-separated segment is escaped with url.PathEscape and the parts
// are re-joined with "/", so slashes survive literally while every other unsafe
// character is percent-encoded.
func escapeDOIPath(doi string) string {
	parts := strings.Split(doi, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// absoluteHTTPURL reports whether raw is an absolute http(s) URL, the only shape
// the download pipeline can stream from.
//
// It is the guard every source that lifts a file location out of someone else's
// markup or JSON applies to that value before handing it downstream. The check is
// on the response, not a judgement about the host: a layout change that put a
// relative path, an empty string or a javascript: URL where a file URL belongs
// would otherwise be passed on as somewhere to fetch from.
func absoluteHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// mirrorOf reduces a file URL to its "scheme://host" origin, used as the result's
// Mirror label and in download error messages. It falls back to the raw URL when
// it cannot be parsed into a host.
func mirrorOf(fileURL string) string {
	if u, err := url.Parse(fileURL); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return fileURL
}
