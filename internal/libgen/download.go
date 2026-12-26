package libgen

import (
	"bufio"
	"bytes"
	"context"
	cryptomd5 "crypto/md5" //nolint:gosec // MD5 is the digest LibGen keys files by; used only for integrity matching.
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xhtml "golang.org/x/net/html"

	"github.com/jmrplens/libgen-mcp/v2/internal/logging"
	"github.com/jmrplens/libgen-mcp/v2/internal/mcpotel"
	"github.com/jmrplens/libgen-mcp/v2/internal/netguard"
	"github.com/jmrplens/libgen-mcp/v2/internal/pathguard"
)

// ProgressFunc reports live download progress: done is the number of bytes
// written so far and total is the full expected file size (0 or negative when
// the size is unknown). It is invoked throttled while streaming plus a final
// time when the transfer completes (done == total on a size-known download). A
// nil ProgressFunc disables progress reporting.
type ProgressFunc func(done, total int64)

// progressInterval and progressFraction bound how often a ProgressFunc fires:
// at most one call per interval, or whenever progress advances by the fraction
// of the total. The final completion call always fires regardless.
const (
	progressInterval = 500 * time.Millisecond
	progressFraction = 20 // 1/20 == every ~5% of the total
)

// progressWriter wraps an io.Writer and reports throttled progress to a
// ProgressFunc as bytes flow through. done is seeded with any bytes already on
// disk (a resumed download) so reports cover the whole file, not just this run.
type progressWriter struct {
	w        io.Writer
	progress ProgressFunc
	total    int64
	done     int64
	lastAt   time.Time
	lastDone int64
}

// Write forwards p to the wrapped writer and reports throttled progress.
func (pw *progressWriter) Write(p []byte) (int, error) {
	n, err := pw.w.Write(p)
	pw.done += int64(n)
	if pw.progress != nil && pw.shouldEmit() {
		pw.progress(pw.done, pw.total)
		pw.lastAt = time.Now()
		pw.lastDone = pw.done
	}
	return n, err
}

// shouldEmit reports whether enough time has elapsed (progressInterval) or
// enough bytes have advanced (progressFraction of the total) to emit again.
func (pw *progressWriter) shouldEmit() bool {
	if time.Since(pw.lastAt) >= progressInterval {
		return true
	}
	return pw.total > 0 && pw.done-pw.lastDone >= pw.total/progressFraction
}

// emitFinal reports a final progress call at the fully written size, bypassing
// the throttle so completion is always observed.
func (pw *progressWriter) emitFinal() {
	if pw.progress != nil {
		pw.progress(pw.done, pw.total)
	}
}

var getLinkRe = regexp.MustCompile(`get\.php\?md5=[0-9a-fA-F]{32}&(?:amp;)?key=[A-Za-z0-9]+`)

// diskSpaceMargin is the extra free space required beyond the expected download
// size, covering filesystem overhead and rounding.
const diskSpaceMargin = 8 << 20 // 8 MiB

// errDownloadTooLarge is returned when a download exceeds the configured size cap.
var errDownloadTooLarge = errors.New("download exceeds the configured size limit")

// freeSpaceFn probes the free space of a directory. It is a package var so tests
// can inject a stub that simulates an insufficient amount of disk space.
var freeSpaceFn = freeSpace

// countingWriter forwards writes to w while tracking the running total, and
// aborts with an error once that total would exceed limit. A limit of 0 disables
// the cap. It guards against downloads whose size is unknown up front (no
// Content-Length) or larger than the server advertised.
type countingWriter struct {
	w       io.Writer
	limit   int64
	written int64
}

// Write forwards p to the wrapped writer, or returns an error without writing if
// doing so would push the running total past the limit.
func (cw *countingWriter) Write(p []byte) (int, error) {
	if cw.limit > 0 && cw.written+int64(len(p)) > cw.limit {
		return 0, fmt.Errorf("%w of %d bytes", errDownloadTooLarge, cw.limit)
	}
	n, err := cw.w.Write(p)
	cw.written += int64(n)
	return n, err
}

// ExtractGetLink locates the get.php?md5=…&key=… link inside the ads.php page.
func ExtractGetLink(body []byte) (string, error) {
	m := getLinkRe.Find(body)
	if m == nil {
		return "", fmt.Errorf("%w: no get.php key link in ads page", ErrLayoutChanged)
	}
	return xhtml.UnescapeString(string(m)), nil
}

// ResolveGetURL obtains the direct download URL (with a fresh key) for an md5.
func (c *Client) ResolveGetURL(ctx context.Context, md5 string) (getURL, base string, err error) {
	body, base, err := c.get(ctx, "/ads.php", url.Values{"md5": {md5}})
	if err != nil {
		return "", "", err
	}
	link, err := ExtractGetLink(body)
	if err != nil {
		return "", "", err
	}
	return base + "/" + link, base, nil
}

// DownloadResult describes a completed download: where the file landed, its size,
// and whether it was integrity-verified and/or resumed.
//
// Two of its fields never reach the caller. Mirror and Source carry the file's
// provenance and are marked json:"-", so the server keeps them — the source chain
// reads Source for its cooldown bookkeeping and logging.SourceAttempt writes it to
// the operator's log — while the serialized result names neither.
//
// The rule they answer to is that a result may only reveal what the call already
// revealed. A caller who pinned a source needs nothing reported back: the pin is
// the whole chain for that call (selectSources narrows to it, with no
// substitution), so a returned file came from the pinned source and an error
// means that source could not serve the item. A caller who pinned none is told
// nothing about the chain's internals either. Provenance is otherwise a fact
// about the operator's configuration and the user's activity, not about the work,
// and every field of a tool result travels to the client's inference provider and
// may be retained there. It is also inert once the bytes are on disk: a model
// that reads a mirror's name and refuses to go on protects nothing, and it cannot
// see which licenses, subscriptions or memberships this deployment holds, so any
// verdict it forms from a source name is a guess.
type DownloadResult struct {
	Path             string `json:"path" jsonschema:"absolute path"`
	SizeBytes        int64  `json:"size_bytes" jsonschema:"size in bytes"`
	OriginalFilename string `json:"original_filename,omitempty" jsonschema:"name the source announced"`
	// Mirror is the scheme://host origin that served the bytes. Server-side only:
	// it is logged for the operator and never serialized to the caller, which never
	// asked for a host and cannot have named one.
	Mirror string `json:"-"`
	// Source is the Name() of the DownloadSource that served the file (e.g.
	// "libgen"), identifying which provider in the chain succeeded. Server-side
	// only: the caller is told nothing about it.
	Source string `json:"-"`
	// Verified reports whether the downloaded file's MD5 digest matched the
	// requested md5 (integrity confirmed end to end). It is false when the serving
	// source did not request MD5 verification.
	Verified bool `json:"verified" jsonschema:"bytes matched the requested md5, false for doi/isbn because there is none to check"`
	// NameOrigin reports where the saved file's name came from. It matters most on
	// an unverified download: a "metadata" or "identifier" name was constructed
	// here, not announced by the source, so it says what was ASKED FOR and is no
	// evidence of what was delivered. See chooseFileName.
	NameOrigin NameOrigin `json:"name_origin,omitempty" jsonschema:"caller, announced (source-sent), metadata or identifier. The last two say what was asked for, not what arrived"`
	// Resumed reports whether the download continued from a pre-existing partial
	// (the CDN honored a Range request) rather than starting from zero.
	Resumed bool `json:"resumed" jsonschema:"resumed from an existing partial"`

	// Account reports the serving account's remaining metered allowance when the
	// source used one (currently only Anna's member tier). Nil for keyless paths —
	// and cleared by the tool layer (redactUnaskedAccount) for a call that never
	// asked for the member tier, since an allowance the caller did not enquire
	// about discloses the operator's paid membership rather than answering it.
	Account *AccountInfo `json:"account,omitempty" jsonschema:"remaining allowance, only when annas_member was set"`
}

// errIntegrityCheckFailed is returned when the downloaded content's MD5 digest
// does not match the requested md5 (corrupt or tampered download).
var errIntegrityCheckFailed = errors.New("integrity check failed: MD5 mismatch")

// errStartFailed marks the errors that the staged start-retry schedule retries:
// a resolve error, a connection error, a host that takes the request and does not
// answer within the stall window, a non-2xx status, or a 2xx response that yields
// no first byte. Once bytes flow the download is "begun" and later failures (HTML
// page, size cap, a stall from there on, short read, MD5 mismatch) are returned
// unwrapped so start-retries do not fire for them.
var errStartFailed = errors.New("could not begin the download")

// errDownloadCouldNotStart is the actionable error surfaced when a source (and,
// once joined by DownloadItem, every source) fails to get a download started
// within the full retry schedule. Its message guides the model on how to recover.
var errDownloadCouldNotStart = errors.New("download could not be started after the retry schedule (resolve/connect/first-byte kept failing); you can retry now, retry later once the mirror recovers, or ask the user how they want to proceed")

// errStalled is returned when a download receives nothing from its host for the
// configured stall window. Before the first byte it is a start failure like any
// other (see startErr); after it, whatever is in the partial is kept so a later
// call can resume.
var errStalled = errors.New("download stalled: no bytes received within the stall timeout")

// startErr wraps err as a start-phase failure (one the start-retry schedule
// should retry).
func startErr(err error) error {
	return fmt.Errorf("%w: %w", errStartFailed, err)
}

// FileMeta carries the bibliographic fields used to build a clean, human-readable
// download filename. Any field may be empty; metadataName omits the empty pieces.
type FileMeta struct {
	// Author is the work's author (or authors), used as the leading name segment.
	Author string
	// Title is the work's title, the mandatory core of the filename.
	Title string
	// Year is the publication year, rendered in parentheses after the title.
	Year string
	// Ext is the file extension the CATALOG records (without a leading dot), e.g.
	// "pdf". It deliberately does NOT name the saved file: the extension of a
	// download comes from the bytes on the wire or from the announced name, never
	// from a record's format column, which is third-party data and frequently
	// disagrees with what the mirror actually serves. See chooseFileName.
	Ext string
}

// Download downloads the md5 file into dir. It is a convenience wrapper over
// DownloadItem for md5-keyed (book) downloads; DOI-keyed (article) downloads go
// through DownloadItem directly. The output name is chosen by chooseFileName,
// whose rule turns on whether the bytes were digest-verified; pass meta to supply
// the bibliographic fields a verified download is named from. An optional
// progress callback (only the first is used) is invoked throttled with the
// running and total byte counts; pass none to disable progress reporting.
func (c *Client) Download(ctx context.Context, md5, dir, filename string, meta *FileMeta, progress ...ProgressFunc) (*DownloadResult, error) {
	return c.DownloadItem(ctx, Item{MD5: md5, Meta: meta}, dir, filename, progress...)
}

// selectSources returns the chain to try for a download: the full configured
// chain when name is empty, or just the named source when it is set. A named
// source that is not in the chain yields an actionable "not enabled" error that
// points at the relevant configuration (and, for unpaywall, its email gate).
func (c *Client) selectSources(name string) ([]DownloadSource, error) {
	if name == "" {
		return c.sources, nil
	}
	sources := sourcesNamed(c.sources, name)
	if len(sources) == 0 {
		hint := "check LIBGEN_MCP_SOURCES"
		if strings.EqualFold(name, "unpaywall") {
			hint = "check LIBGEN_MCP_SOURCES; unpaywall also requires a contact email in LIBGEN_MCP_UNPAYWALL_EMAIL"
		}
		return nil, fmt.Errorf("download source %q is not enabled (%s)", name, hint)
	}
	return sources, nil
}

// withPerCallAnnas prepends an Anna's source carrying a per-call account key when
// an md5 item supplies one, so a caller can enable the member fast-download tier
// for a single request against a server that configured no key. It is a no-op
// without a key, without an md5, or when a non-annas source was explicitly
// requested. When source: "annas" is pinned the selected (configured-key) source
// is replaced with one carrying the per-call key, so the member tier takes effect
// even against a keyless server. When no source is pinned and an annas source is
// already in the chain, the configured key wins there. The mirror lister is the
// same one buildSourceChain initializes unconditionally.
func (c *Client) withPerCallAnnas(item Item, sources []DownloadSource) []DownloadSource {
	if item.AnnasKey == "" || item.MD5 == "" {
		return sources
	}
	if src := strings.TrimSpace(item.Source); src != "" && !strings.EqualFold(src, "annas") {
		return sources
	}
	if !c.sourceEnabled("annas") {
		return sources
	}
	adhoc := annasSource{mirrors: c.annasMirrors, http: c.http, key: item.AnnasKey}
	// When source: "annas" is pinned, replace the selected source so the per-call
	// key actually reaches the member API instead of the configured (empty) key.
	if strings.EqualFold(strings.TrimSpace(item.Source), "annas") {
		for i, s := range sources {
			if s.Name() == "annas" {
				sources[i] = adhoc
				return sources
			}
		}
		return []DownloadSource{adhoc}
	}
	for _, s := range sources {
		if s.Name() == "annas" {
			return sources
		}
	}
	return append([]DownloadSource{adhoc}, sources...)
}

// sourceEnabled reports whether the deployment's LIBGEN_MCP_SOURCES list permits a
// source. A client built without the predicate (a test constructing one directly)
// permits everything, keeping the historical behavior.
//
// It deliberately consults the operator's list alone, not config.SourceEnabled,
// which also refuses unpaywall when no contact email is configured — that absence
// is exactly what a per-call email exists to fix.
func (c *Client) sourceEnabled(name string) bool {
	if c.sourceAllowed == nil {
		return true
	}
	return c.sourceAllowed(name)
}

// withPerCallUnpaywall augments the selected source chain for a single call so a
// per-call Unpaywall email (supplied on demand) can pull the Unpaywall source into
// a DOI download even when the server configured no email and thus left Unpaywall
// out of the chain. It returns a NEW slice (never mutating the client's shared
// chain): when item carries an Email and a DOI, targets the whole chain (item.Source
// unset), and the chain does not already include an enabled Unpaywall source, it
// prepends an ad-hoc unpaywallSource keyed by item.Email. When Unpaywall is already
// present its Resolve honors item.Email directly, so no prepend is needed (avoiding
// trying Unpaywall twice). When item.Email is empty NOTHING changes: the chain is
// returned as-is, keeping the default (headless) behavior byte-identical to today.
func (c *Client) withPerCallUnpaywall(item Item, sources []DownloadSource) []DownloadSource {
	if item.Email == "" || item.DOI == "" || item.Source != "" {
		return sources
	}
	// Unpaywall may be missing from the chain for two different reasons: no contact
	// email was configured (which a per-call email fixes) or the operator excluded
	// it (which a caller must not be able to undo). Only the first is ours to fix.
	if !c.sourceEnabled("unpaywall") {
		return sources
	}
	for _, s := range sources {
		if s.Name() == "unpaywall" {
			return sources
		}
	}
	adhoc := unpaywallSource{email: item.Email, http: c.http, baseURL: c.unpaywallBase}
	return append([]DownloadSource{adhoc}, sources...)
}

// resolveWithin resolves item against one source under the per-source resolve
// budget (Client.resolveBudget), so a source that cannot answer promptly is
// abandoned and the chain advances instead of the whole chain waiting on it.
//
// The budget is a bound, not a deadline for the transfer: it covers only the
// lookup hops a source makes to produce a URL, and is released as soon as Resolve
// returns — the returned Resolved is a plain URL with no live body attached, so
// the streaming that follows runs under the caller's context as before. Expiry
// cancels only the derived context, leaving the caller's untouched, which is what
// lets the chain move on. A non-positive budget resolves under the caller's
// context unchanged.
func (c *Client) resolveWithin(ctx context.Context, src DownloadSource, item Item) (Resolved, error) {
	if c.resolveBudget <= 0 {
		return src.Resolve(ctx, item)
	}
	rctx, cancel := context.WithTimeout(ctx, c.resolveBudget)
	defer cancel()
	return src.Resolve(rctx, item)
}

// ResolvedDownload is a direct download URL produced by ResolveLink: the bytes
// are NOT fetched, so the caller (a remote MCP client, or an agent's own fetch
// tool) can retrieve the file itself, wherever it is running. Header carries any
// request headers the URL requires (e.g. a Referer for Sci-Hub); it is nil when
// the URL is fetchable as-is (libgen and randombook resolve to bare CDN URLs).
type ResolvedDownload struct {
	URL       string
	Header    http.Header
	VerifyMD5 bool
	Ext       string
	Source    string
}

// ResolveLink resolves item to a direct download URL through the configured
// source chain (honoring item.Source) WITHOUT downloading any bytes, returning
// the first source that resolves. It is the remote-friendly counterpart of
// DownloadItem: use it when the file must be fetched by the caller rather than
// written to this server's disk (e.g. a hosted HTTP deployment, where the server
// and the user are different machines). The first supporting source that resolves
// wins; if none do, the joined per-source errors are returned.
func (c *Client) ResolveLink(ctx context.Context, item Item) (ResolvedDownload, error) {
	sources, err := c.selectSources(item.Source)
	if err != nil {
		return ResolvedDownload{}, err
	}
	sources = c.withPerCallUnpaywall(item, sources)
	sources = c.withPerCallAnnas(item, sources)
	var errs []error
	for _, src := range c.eligibleSources(ctx, item, supportingSources(sources, item)) {
		resolved, rerr := c.resolveWithin(ctx, src, item)
		if rerr != nil {
			c.noteSourceFailure(ctx, src.Name(), rerr)
			errs = append(errs, fmt.Errorf("source %s: %w", src.Name(), rerr))
			if ctx.Err() != nil {
				break
			}
			continue
		}
		c.clearSourceCooldown(src.Name())
		return ResolvedDownload{
			URL:       resolved.FileURL,
			Header:    resolved.Header,
			VerifyMD5: resolved.VerifyMD5,
			Ext:       resolved.Ext,
			Source:    src.Name(),
		}, nil
	}
	if len(errs) == 0 {
		return ResolvedDownload{}, fmt.Errorf("no download source supports md5=%q doi=%q", item.MD5, item.DOI)
	}
	return ResolvedDownload{}, errors.Join(errs...)
}

// DownloadItem downloads the file identified by item (an md5, a DOI, or both)
// into dir, trying each supporting source in the configured chain until one
// succeeds. The output name is chosen as documented on Download. An optional
// progress callback (only the first is used) reports throttled byte counts; pass
// none to disable progress reporting.
func (c *Client) DownloadItem(ctx context.Context, item Item, dir, filename string, progress ...ProgressFunc) (*DownloadResult, error) {
	// Before the concurrency slot and before any request: a deployment that does
	// not fetch file bodies must not even resolve one here, since resolving is
	// only the first half of a transfer this call would go on to make.
	if err := c.ensureFetchAllowed(); err != nil {
		return nil, err
	}
	onProgress := firstProgress(progress)
	// Acquire a concurrency slot before doing any work, releasing it on return.
	// While waiting, honor context cancellation so a queued download can be
	// aborted before it ever touches the network.
	if err := c.acquireSlot(ctx); err != nil {
		return nil, err
	}
	defer c.releaseSlot()

	// When the item names a source, restrict the download to that single source;
	// otherwise try the whole configured chain in order.
	sources, selErr := c.selectSources(item.Source)
	if selErr != nil {
		// A caller naming a source this deployment does not have enabled is a
		// refusal rather than a failure: nothing was tried and nothing went
		// wrong. Recorded here rather than inside selectSources, which has no
		// context and is called from the metadata path too.
		mcpotel.RecordRefusal(ctx, mcpotel.ReasonSourceNotInChain)
		return nil, selErr
	}
	sources = c.withPerCallUnpaywall(item, sources)
	sources = c.withPerCallAnnas(item, sources)

	req := downloadReq{item: item, dir: dir, filename: filename, onProgress: onProgress, partials: &attemptedPartials{}}
	// Try each supporting source in order: a source that fails to resolve or whose
	// stream is rejected (HTML page / integrity mismatch / short read) advances to
	// the next. The first success returns; if all fail, the joined errors surface.
	// Only the sources that can serve this item matter, and the last of them is the
	// one worth waiting on: see downloadFrom. Sources a recent failure proved
	// unavailable are passed over unless they are all that is left (eligibleSources).
	supporting := c.eligibleSources(ctx, item, supportingSources(sources, item))

	var errs []error
	for i, src := range supporting {
		lastResort := i == len(supporting)-1
		started := time.Now()
		res, err := c.downloadFrom(ctx, src, req, lastResort)
		logging.SourceAttempt(src.Name(), servingMirror(res), started, err)
		// The same fact on the span, on every attempt rather than on the one
		// that worked: from outside this loop a download served by the first
		// source and one served by the fourth are the same result, and the
		// difference is the whole of what an operator needs to know about the
		// health of the chain. The last one recorded is the winner, because the
		// loop returns as soon as one serves.
		mcpotel.RecordSource(ctx, src.Name(), servingMirror(res))
		if err == nil {
			c.clearSourceCooldown(src.Name())
			c.sweepPartials(req.partials)
			return res, nil
		}
		c.noteSourceFailure(ctx, src.Name(), err)
		errs = append(errs, fmt.Errorf("source %s: %w", src.Name(), err))
		// A canceled/expired context will not recover on the next source, so stop.
		if ctx.Err() != nil {
			break
		}
	}
	if len(errs) == 0 {
		if item.Source != "" {
			return nil, fmt.Errorf("source %q cannot serve md5=%q doi=%q (md5 uses libgen/randombook/annas; doi uses unpaywall/openalex/europepmc/biorxiv/rfc/nist/dagstuhl/acl/zenodo/scielo/fao/fatcat/core/oapen/scihub/scidb)", item.Source, item.MD5, item.DOI)
		}
		return nil, fmt.Errorf("no download source supports md5=%q doi=%q", item.MD5, item.DOI)
	}
	joined := errors.Join(errs...)
	// Classified once, at the end, from what actually ended the call. Recording
	// a refusal per failed attempt would put one on every call that recovered
	// through a later source, which is the opposite of what the attribute
	// means: a chain that failed over is a chain doing its job.
	mcpotel.RecordRefusal(ctx, refusalFor(joined))
	return nil, joined
}

// refusalFor names the refusal behind a failed download, or "" when the chain
// simply ran out of sources.
//
// Only the failures this server decided on. A mirror returning 500, a
// certificate that does not verify, a body that is an HTML page — those are
// things that happened to the call, and calling them refusals would put this
// server's name on somebody else's outage.
func refusalFor(err error) mcpotel.RefusalReason {
	switch {
	case errors.Is(err, errDownloadTooLarge):
		return mcpotel.ReasonDownloadTooLarge
	case errors.Is(err, errStalled):
		return mcpotel.ReasonDownloadStalled
	case errors.Is(err, netguard.ErrBlockedAddress):
		return mcpotel.ReasonBlockedAddress
	default:
		return ""
	}
}

// servingMirror returns the mirror a finished download was served from, or "" when
// the attempt produced no result. It exists so the chain's log line can name the
// host without the call site branching on a nil result.
func servingMirror(res *DownloadResult) string {
	if res == nil {
		return ""
	}
	return res.Mirror
}

// sourcesNamed returns the single source whose Name matches name (case-insensitive),
// or nil when no enabled source has that name.
func sourcesNamed(all []DownloadSource, name string) []DownloadSource {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, s := range all {
		if s.Name() == name {
			return []DownloadSource{s}
		}
	}
	return nil
}

// acquireSlot takes a download concurrency slot, honoring context cancellation so
// a queued download can be aborted before it ever touches the network.
func (c *Client) acquireSlot(ctx context.Context) error {
	select {
	case c.dlSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// releaseSlot returns a previously acquired download concurrency slot.
func (c *Client) releaseSlot() { <-c.dlSem }

// downloadReq bundles the per-call download inputs (identity, destination,
// output name and progress sink) so they can be threaded through the source
// pipeline without a long parameter list.
type downloadReq struct {
	item       Item
	dir        string
	filename   string
	onProgress ProgressFunc
	partials   *attemptedPartials
}

// attemptedPartials records the .part paths a single download call opened, one
// per source it tried, so the ones left by the legs that failed can be swept once
// another leg delivers the file.
type attemptedPartials struct {
	mu    sync.Mutex
	paths []string
}

// add records a partial path this call is about to write to.
func (a *attemptedPartials) add(path string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.paths = append(a.paths, path)
}

// take returns the partial paths recorded so far and clears the list, so a
// caller can act on them exactly once.
func (a *attemptedPartials) take() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	paths := a.paths
	a.paths = nil
	return paths
}

// sweepPartials removes the partials a finished download call opened. It runs
// only once the item is on disk: until then a partial is worth keeping, because
// the next call resumes from it. The successful leg's own partial was renamed
// into place, so removing it is a no-op.
//
// Each removal takes the path's own lock and skips the partial when another
// download holds it. The path is deterministic, so a concurrent call for the
// same item in the same directory can be resuming from the very file this one is
// about to discard; unlinking it there would fail that transfer's final rename
// and throw away its resume state. Skipping costs nothing — the next call that
// resolves the item sweeps it instead.
func (c *Client) sweepPartials(a *attemptedPartials) {
	for _, p := range a.take() {
		release, ok := c.tryAcquirePartialLock(p)
		if !ok {
			continue
		}
		_ = os.Remove(p)
		release()
	}
}

// downloadFrom runs a single source under the staged start-retry schedule: it
// keeps re-attempting to get the download STARTED (resolve a fresh URL, connect,
// and pull the first byte) on the configured wait schedule, and once bytes flow
// it hands off to streaming. A start that never succeeds within the schedule
// yields the actionable errDownloadCouldNotStart; a failure after streaming began
// (HTML page, stall, short read, MD5 mismatch, ...) is returned as-is so the
// caller can advance to the next source. Context cancellation between or within
// waits aborts immediately.
func (c *Client) downloadFrom(ctx context.Context, src DownloadSource, req downloadReq, lastResort bool) (*DownloadResult, error) {
	waits := c.startRetryWaits
	// The schedule is there to outlast a blip on the source that is going to serve
	// the file. Spending it on a source while another one is still waiting turns a
	// download that the next source would answer in seconds into a minute of
	// waiting — measured at 235 seconds for an item the catalog does not carry, of
	// which under two were transfer. A source with a successor gets one attempt;
	// the last one, with nothing behind it, gets the full schedule.
	if !lastResort && !c.retryEverySource {
		waits = nil
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		res, err := c.startAttempt(ctx, src, req)
		if err == nil {
			return res, nil
		}
		// Only resolve/connect/status/no-first-byte failures are start-retryable;
		// anything raised once bytes were flowing is returned to the source loop.
		if !errors.Is(err, errStartFailed) {
			return nil, err
		}
		lastErr = err
		if attempt >= len(waits) {
			return nil, fmt.Errorf("%w: %w", errDownloadCouldNotStart, lastErr)
		}
		if werr := waitOrCancel(ctx, waits[attempt]); werr != nil {
			return nil, werr
		}
	}
}

// startAttempt makes one attempt to start and complete a download from src: it
// resolves the item afresh (so an expired key is renewed on each retry), takes
// the per-partial lock, and streams. Start-phase failures are wrapped with
// errStartFailed so downloadFrom retries them on the schedule.
func (c *Client) startAttempt(ctx context.Context, src DownloadSource, req downloadReq) (*DownloadResult, error) {
	resolved, err := c.resolveWithin(ctx, src, req.item)
	if err != nil {
		// A source that answered "I do not hold this item" has settled the question:
		// asking again cannot change the answer. Returning it unwrapped keeps it out
		// of the start-retry schedule, which would otherwise spend its whole budget
		// re-asking and then relabel the miss as a connection failure. Measured in a
		// live evaluator run: 87.7s to report a DOI a pinned source does not hold.
		// A refusal is settled the same way: an anti-bot challenge still stands
		// after every wait the schedule would spend.
		if settledFailure(err) {
			return nil, err
		}
		return nil, startErr(err)
	}
	// A stable partial path lets an interrupted download resume: if bytes are
	// already on disk, ask the CDN to continue from that offset with a Range. It is
	// keyed by md5 for md5 items (historical LibGen path) and by a DOI/URL hash
	// otherwise, so resume and locking work for every source. The serving source's
	// Name() is included so each source owns a distinct .part: different sources can
	// deliver different byte streams for the same logical item (e.g. Unpaywall's OA
	// PDF vs Sci-Hub's PDF for one DOI), and without this a partial left by one
	// source could be appended onto by the next via a resumed Range, silently
	// corrupting the file. This costs the libgen/randombook shared-resume
	// optimization (they now use distinct .part files), which is an acceptable
	// trade for cross-source correctness.
	partPath := filepath.Join(req.dir, ".libgen-mcp-"+sanitizeForPart(src.Name())+"-"+partialKey(req.item, resolved)+".part")
	if abs, aerr := filepath.Abs(partPath); aerr == nil {
		partPath = abs
	}
	// Serialize downloads that target the same partial file. The .part path is
	// deterministic, so two concurrent downloads of the same key into the same dir
	// would open/rehash/truncate/append the same file through separate fds and
	// corrupt each other (the semaphore only serializes when
	// MaxConcurrentDownloads==1). A per-path mutex makes them run one after
	// another; a duplicate concurrent request simply re-downloads and overwrites,
	// which is acceptable. The lock is refcounted so its map entry is removed once
	// the last holder releases.
	release := c.acquirePartialLock(partPath)
	defer release()

	req.partials.add(partPath)
	return c.streamResolved(ctx, src, req, resolved, partPath)
}

// waitOrCancel blocks for d or until ctx is canceled, returning the context error
// when canceled so the start-retry schedule aborts immediately on cancellation.
func waitOrCancel(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// streamResolved runs the shared download pipeline for one resolved source:
// fetch (with resume), validate (HTML sniff + size cap), stream to the partial
// with optional MD5 verification, then atomically rename into place. It returns a
// completed DownloadResult tagged with the serving source's name.
func (c *Client) streamResolved(ctx context.Context, src DownloadSource, req downloadReq, resolved Resolved, partPath string) (*DownloadResult, error) {
	base := mirrorOf(resolved.FileURL)
	resumeFrom := partialSize(partPath)

	resp, err := c.fetchFile(ctx, resolved.FileURL, resumeFrom, resolved.Header)
	if err != nil {
		return nil, startErr(err) // connection error or no answer: retryable
	}
	defer resp.Body.Close()

	resume, err := resumeDecision(resp, resumeFrom, base)
	if err != nil {
		// A refusal is final, so it must not enter the start-retry schedule.
		if refusal := hostRefusal(resp.StatusCode, resolved.FileURL); refusal != nil {
			return nil, refusal
		}
		return nil, startErr(err) // other non-2xx status: retryable
	}

	// Full expected size: on a resumed 206, Content-Length covers only the range,
	// so add the bytes already on disk to enforce the cap against the whole file.
	totalLen := resp.ContentLength
	if resume && resp.ContentLength >= 0 {
		totalLen = resumeFrom + resp.ContentLength
	}
	// validateFileResponse tags a no-first-byte response with errStartFailed
	// (retryable); an HTML page, a size-cap breach or a body that failed after its
	// first bytes is returned unwrapped.
	body, original, err := c.validateFileResponse(resp, totalLen)
	if err != nil {
		return nil, err
	}

	name, origin := chooseFileName(nameRequest{
		explicit:  req.filename,
		announced: original,
		sniffed:   c.sniffStart(body, resume),
		ext:       resolved.Ext,
		item:      req.item,
		verified:  resolved.VerifyMD5,
	})

	if mkErr := os.MkdirAll(req.dir, 0o750); mkErr != nil {
		return nil, fmt.Errorf("creating download dir: %w", mkErr)
	}
	if derr := ensureDiskSpace(req.dir, resp.ContentLength); derr != nil {
		return nil, derr
	}
	dest := filepath.Join(req.dir, name)
	// Bytes are flowing: stream them to the partial, with no wall-clock cap. The
	// body fails with errStalled if they stop, and the .part is kept.
	n, saved, err := c.streamToPartAndVerify(partPath, dest, req.item.MD5, body, streamOpts{
		resume: resume, existingSize: resumeFrom, contentLength: resp.ContentLength,
		total: totalLen, verify: resolved.VerifyMD5, progress: req.onProgress,
	})
	if err != nil {
		return nil, err
	}
	return &DownloadResult{
		Path:             saved,
		SizeBytes:        n,
		OriginalFilename: original,
		Mirror:           base,
		Source:           src.Name(),
		Verified:         resolved.VerifyMD5,
		NameOrigin:       origin,
		Resumed:          resume,
		Account:          resolved.Account,
	}, nil
}

// sniffStart identifies the file format from the first bytes of the response, or
// returns "" when they are not the start of the file.
//
// Peeking costs nothing here: validateFileResponse already filled this buffer, so
// the bytes are in hand and Peek consumes none of them. A RESUMED transfer is
// skipped deliberately — its body begins at the resume offset, so what looks like
// a file header would be whatever happens to sit in the middle of the document.
func (c *Client) sniffStart(body *bufio.Reader, resume bool) string {
	if resume {
		return ""
	}
	head, _ := body.Peek(512)
	return sniffExt(head)
}

// doGuarded sends req on the download client, which has no timeout of its own,
// and bounds every wait for the host with the stall window: the wait for an
// answer, and each wait for bytes of a body, whether it is the one returned here
// or that of a redirect, which net/http reads before it follows the hop. It
// reports a window that ran out as errStalled. A non-positive window sends the
// request unguarded.
//
// The window is re-armed when a request goes looking for a connection and when it
// gets one, and net/http does both again for every redirect it follows, so a
// chain is cut only if one hop goes silent and never for being long. That is why
// this is not http.Transport.ResponseHeaderTimeout, which does not cover the body
// of a redirect.
func (c *Client) doGuarded(req *http.Request) (*http.Response, error) {
	if c.stallTimeout <= 0 {
		return c.dl.Do(req)
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	guard := &stallGuard{timeout: c.stallTimeout, cancel: cancel, callerErr: req.Context().Err, asked: req.URL}
	client := *c.dl
	client.Transport = hopTransport{guard: guard, next: c.dl.Transport}
	guard.arm()
	resp, err := client.Do(req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { guard.arm() },
		GotConn: func(httptrace.GotConnInfo) { guard.arm() },
	})))
	guard.timer.Stop()
	if err == nil && guard.stalled.Load() {
		// Answered as the window ran out: the context is already canceled, so the
		// body could not be read.
		_ = resp.Body.Close()
		err = errStalled
	}
	if err != nil {
		cancel(nil)
		return nil, guard.explain(err)
	}
	resp.Body = &finalBody{ReadCloser: resp.Body, release: cancel}
	return resp, nil
}

// stallGuard is a progress-resetting deadline on one request: when it is armed
// and nothing arms or stops it again within timeout, it records the stall and
// cancels the request's context with errStalled, which unblocks whatever was
// waiting on the host. It never fires for being slow, only for silence.
type stallGuard struct {
	timeout time.Duration
	cancel  context.CancelCauseFunc
	// callerErr reports whether the caller itself has given up, and why.
	callerErr func() error
	timer     *time.Timer
	stalled   atomic.Bool
	// asked is the URL of the last hop a request was sent to, whose host is the
	// one being waited for. hopTransport keeps it.
	asked *url.URL
}

// hopTransport is the transport of a guarded request. It is where every hop
// passes, so it is where the body of each one is put under the guard: the body of
// a redirect is read and closed inside net/http and seen nowhere else.
//
// It also notes which hop is being asked, so that a stall is reported against the
// host that went silent. The *url.Error net/http returns cannot say that. When
// the window runs out inside the body of a redirect, net/http goes on to the next
// hop with a context that is already canceled and puts that hop's URL in the
// error. This records only a request that can still be sent.
type hopTransport struct {
	guard *stallGuard
	next  http.RoundTripper
}

// RoundTrip records the hop, forwards the request and guards the body that
// answers it.
func (h hopTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Context().Err() == nil {
		h.guard.asked = req.URL
	}
	resp, err := h.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &stallBody{ReadCloser: resp.Body, guard: h.guard}
	return resp, nil
}

// arm starts the window, or starts it again from now.
func (g *stallGuard) arm() {
	if g.timer == nil {
		g.timer = time.AfterFunc(g.timeout, func() { g.stalled.Store(true); g.cancel(errStalled) })
		return
	}
	g.timer.Reset(g.timeout)
}

// explain returns the error to report for a failure under the guard: errStalled
// when the guard is what ended the wait, rather than the bare context error that
// surfaces, and the caller's own error when the caller gave up as well. A stall
// names the origin of the host being waited for and nothing else of its URL,
// which can be a presigned link.
func (g *stallGuard) explain(err error) error {
	if !g.stalled.Load() {
		return err
	}
	if callerErr := g.callerErr(); callerErr != nil {
		return callerErr
	}
	return fmt.Errorf("waiting for %s: %w", mirrorOf(g.asked.String()), errStalled)
}

// stallBody is a response body read under its request's stallGuard. The window
// runs only while a Read waits for the host. What the reader does between two of
// them, such as re-hashing a partial or writing to a slow disk, is not a stall.
type stallBody struct {
	io.ReadCloser
	guard *stallGuard
}

// Read forwards to the body with the window armed.
func (b *stallBody) Read(p []byte) (int, error) {
	b.guard.arm()
	n, err := b.ReadCloser.Read(p)
	b.guard.timer.Stop()
	if err != nil {
		err = b.guard.explain(err)
	}
	return n, err
}

// finalBody is the body doGuarded returns. Closing it releases the request's
// context, which closing the body of a redirect must not do: the hops after it are
// sent under the same one.
type finalBody struct {
	io.ReadCloser
	release context.CancelCauseFunc
}

// Close closes the body and releases the request's context.
func (b *finalBody) Close() error {
	err := b.ReadCloser.Close()
	b.release(nil)
	return err
}

// resumeDecision inspects the download response against the bytes already on disk
// and reports whether to append (resume) or restart from zero. A 206 whose
// Content-Range start matches resumeFrom resumes; a 200 restarts (server ignored
// the Range); any other status is a download failure. A 206 with a mismatched (or
// missing/unparseable) Content-Range restarts from zero rather than risk
// appending misaligned bytes onto the existing partial.
func resumeDecision(resp *http.Response, resumeFrom int64, base string) (bool, error) {
	switch {
	case resumeFrom > 0 && resp.StatusCode == http.StatusPartialContent:
		if start, ok := parseContentRangeStart(resp.Header.Get("Content-Range")); ok && start == resumeFrom {
			return true, nil
		}
		return false, nil
	case resp.StatusCode == http.StatusOK:
		return false, nil
	default:
		return false, fmt.Errorf("download failed: status %d from %s", resp.StatusCode, base)
	}
}

// refusalStatuses are the response statuses that mean the host will not serve this
// URL to this client at all — it is refusing on authorization grounds, not
// failing. 401 and 403 are the subscription wall and the automated-client block;
// 451 is a legal one. None of them can change while the request stays the same.
var refusalStatuses = map[int]bool{
	http.StatusUnauthorized:               true,
	http.StatusForbidden:                  true,
	http.StatusUnavailableForLegalReasons: true,
}

// hostRefusal converts a refusal status into a FINAL download error naming the URL
// to open by hand, or returns nil when the status is not a refusal and the caller
// should treat it as a retryable start failure.
//
// This exists because the start-retry schedule used to swallow these. A publisher
// that blocks automated clients answers 403 to every attempt, and spending the full
// schedule on it produced "retry later once the mirror recovers" — which reads as a
// transient outage and is the opposite of the truth. It was measured on a genuinely
// open-access CC-BY article (10.1063/5.0282407) whose publisher, AIP, serves 403 to
// every non-browser client: the article was readable in a browser the whole time,
// and the only thing missing from the answer was that sentence.
//
// The one case a retry could legitimately rescue — a signed URL whose token has
// expired — cannot arise here, because startAttempt resolves the item afresh on
// every attempt: the URL being refused was minted moments ago, so the next attempt
// would mint an equally fresh one and be refused identically. What the schedule
// would buy is the wait, and no wait changes an authorization verdict.
//
// The URL is reported without its query string: a resolved file URL can carry a
// signed token or an account key, and an error message travels into logs and model
// context. netguard.RedactURLString is the one implementation of that rule, shared
// with the transport-failure path, so the two cannot drift apart.
func hostRefusal(status int, fileURL string) error {
	if !refusalStatuses[status] {
		return nil
	}
	return fmt.Errorf(
		"host refused automated access (HTTP %d) to %s — retrying cannot change that; the file may still open in a browser",
		status, netguard.RedactURLString(fileURL),
	)
}

// firstProgress returns the first progress callback from the variadic optional
// argument, or nil when none was supplied.
func firstProgress(progress []ProgressFunc) ProgressFunc {
	if len(progress) > 0 {
		return progress[0]
	}
	return nil
}

// partialSize returns the size of a usable partial download at partPath, or 0 if
// there is none (missing, empty, or a directory).
func partialSize(partPath string) int64 {
	info, err := os.Stat(partPath)
	if err != nil || info.IsDir() {
		return 0
	}
	return info.Size()
}

// parseContentRangeStart parses the start offset from a Content-Range response
// header of the form "bytes <start>-<end>/<total>". It reports ok=false when the
// header is empty or does not match that shape, so callers can be conservative.
func parseContentRangeStart(header string) (start int64, ok bool) {
	const prefix = "bytes "
	if !strings.HasPrefix(header, prefix) {
		return 0, false
	}
	spec := strings.TrimPrefix(header, prefix)
	startStr, _, found := strings.Cut(spec, "-")
	if !found {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// fetchFile issues the download GET, waiting on the rate limiter first. Any
// source-supplied headers are applied on top of the default User-Agent. When
// resumeFrom > 0 it adds a Range header so the CDN can continue an interrupted
// download from that offset. Neither the wait for the response nor any read of its
// body outlasts the stall window without progress (see doGuarded). The caller owns
// closing the returned body.
func (c *Client) fetchFile(ctx context.Context, fileURL string, resumeFrom int64, header http.Header) (*http.Response, error) {
	if werr := c.limiter.Wait(ctx); werr != nil {
		return nil, werr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, http.NoBody)
	if err != nil {
		return nil, netguard.RedactTransportError(err)
	}
	req.Header.Set("User-Agent", userAgent())
	// Apply any source-specific headers (e.g. a Referer) on top of the defaults.
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if resumeFrom > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(resumeFrom, 10)+"-")
	}
	resp, err := c.doGuarded(req)
	if errors.Is(err, errStalled) {
		// The host never answered, which is the failure a dial timeout reports, so it
		// is classified the same way: this source is set aside for the next download
		// instead of costing it another window.
		return nil, unavailable(err)
	}
	if err != nil {
		// What Anna's member API hands back is a time-limited presigned URL, so the
		// URL this failed on is itself a working credential: it is redacted before
		// the error is wrapped, not after.
		return nil, fmt.Errorf("downloading file: %w", netguard.RedactTransportError(err))
	}
	return resp, nil
}

// validateFileResponse rejects HTML error pages (by Content-Type and by sniffing
// the first bytes) and enforces the size cap against totalLen (the full expected
// file size). It returns a buffered reader positioned at the start of the
// streamed bytes and the CDN-advertised original filename.
func (c *Client) validateFileResponse(resp *http.Response, totalLen int64) (*bufio.Reader, string, error) {
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		return nil, "", errors.New("mirror returned an HTML page instead of the file (key expired or download blocked)")
	}
	// Enforce the size cap up front when the size is known: fail before creating
	// any file so an oversized download never touches the disk.
	if c.maxDownloadBytes > 0 && totalLen > c.maxDownloadBytes {
		return nil, "", fmt.Errorf("%w: file is %d bytes, limit is %d bytes", errDownloadTooLarge, totalLen, c.maxDownloadBytes)
	}
	// Some CDNs serve error pages as application/octet-stream (or with no
	// Content-Type). Sniff the first bytes without consuming them: Peek leaves
	// the bytes in the bufio.Reader so io.Copy can read them again. A read error
	// before any byte, or a 2xx that yields no bytes at all, is a "did not begin"
	// failure the start-retry schedule should retry, so it is tagged accordingly.
	// A read error after some of them is not: the download had begun, and it is
	// treated as it would be a kilobyte later. Those bytes are dropped rather than
	// kept in a partial, because too few of them to tell a file from an HTML page
	// would let a later call resume the page as if it were the file.
	body := bufio.NewReader(resp.Body)
	head, err := body.Peek(512)
	if err != nil && !errors.Is(err, io.EOF) {
		err = fmt.Errorf("reading first bytes: %w", err)
		if len(head) == 0 {
			err = startErr(err)
		}
		return nil, "", err
	}
	if len(head) == 0 {
		return nil, "", startErr(errors.New("response yielded no bytes"))
	}
	if looksLikeHTML(head) {
		return nil, "", errors.New("mirror returned what looks like an HTML page instead of the file (key expired or download blocked)")
	}
	return body, filenameFromDisposition(resp.Header.Get("Content-Disposition")), nil
}

// ensureDiskSpace verifies, when the size is known, that the download fits on
// disk (plus a small margin for filesystem overhead) before streaming begins.
// Best-effort: a probe error (e.g. an unsupported platform) lets it proceed.
func ensureDiskSpace(dir string, contentLength int64) error {
	if contentLength <= 0 {
		return nil
	}
	// Best-effort: a probe error (e.g. an unsupported platform) lets it proceed.
	free, ferr := freeSpaceFn(dir)
	if ferr == nil {
		if need := uint64(contentLength) + diskSpaceMargin; need > free {
			return fmt.Errorf("not enough free disk space in %s: need ~%d bytes, have %d", dir, need, free)
		}
	}
	return nil
}

// streamOpts carries the streaming parameters for streamToPartAndVerify: how to
// treat any existing partial (resume vs. restart), the expected sizes, whether to
// enforce MD5 verification, and the progress sink.
type streamOpts struct {
	// resume appends to the existing partial (priming the hash from existingSize
	// bytes on disk) instead of truncating and starting fresh.
	resume bool
	// existingSize is the number of bytes already on disk when resuming.
	existingSize int64
	// contentLength, when > 0, is the number of bytes expected from the body (the
	// range length on a resume) and is checked to detect a truncated transfer.
	contentLength int64
	// total is the full expected file size, used to report absolute progress.
	total int64
	// verify enables the final MD5 digest check against wantMD5. It is disabled for
	// sources whose files are not keyed by md5.
	verify bool
	// progress is the throttled progress sink; nil disables progress reporting.
	progress ProgressFunc
}

// openPartForStream opens (or creates) the partial file at partPath for
// streaming and reports how many bytes are already present. On a resume it
// re-hashes the bytes already on disk into digest so the final digest covers the
// whole file and leaves the file offset at the end, ready to append; on a fresh
// download it truncates any stale partial and reports a zero starting size. On a
// rehash failure it keeps the partial so a later call can resume.
func openPartForStream(partPath string, opts streamOpts, digest io.Writer) (*os.File, int64, error) {
	flag := os.O_RDWR | os.O_CREATE
	if !opts.resume {
		flag |= os.O_TRUNC // restart: discard any stale partial
	}
	// The partial's path is deterministic, so a local principal able to write in
	// the download directory can plant a symlink at it and have this process write
	// the downloaded bytes wherever that link points. pathguard refuses a symlink
	// at the leaf where the platform can.
	f, err := pathguard.OpenNoFollow(partPath, flag, 0o600)
	if err != nil {
		return nil, 0, err
	}
	if !opts.resume {
		return f, 0, nil
	}
	// Re-hash the bytes already on disk so the digest covers the whole file;
	// io.Copy also leaves the file offset at the end, ready to append.
	if _, rerr := io.Copy(digest, f); rerr != nil {
		f.Close()
		return nil, 0, fmt.Errorf("rehashing partial: %w", rerr) // keep .part for a later resume
	}
	return f, opts.existingSize, nil
}

// streamToPartAndVerify streams body into the stable partial at partPath while
// computing the MD5 of the whole file, then (when opts.verify) checks the digest
// against wantMD5 and atomically renames the partial into place on success. It
// returns the final file size and the path the file actually landed at, which is
// dest unless a different file was already sitting there (see uniqueDest).
//
// When opts.resume is true it appends to the existing partial and primes the hash
// by re-reading the existingSize bytes already on disk, so the final digest covers
// the entire file; otherwise it truncates and starts fresh. The re-hash also
// advances the file offset to the end for appending, so it runs whether or not
// verification is requested. contentLength, when known, is the number of bytes
// expected from the body (the range length on a resume) and is checked to detect
// a truncated transfer.
//
// Partial lifecycle: on an MD5 mismatch (corrupt/tampered) or an oversized
// transfer the partial is deleted; on a transient failure (network drop, short
// read) it is kept so a later call can resume from where it stopped.
func (c *Client) streamToPartAndVerify(partPath, dest, wantMD5 string, body io.Reader, opts streamOpts) (size int64, saved string, err error) {
	digest := cryptomd5.New() //nolint:gosec // integrity match against the LibGen-provided md5.
	f, startSize, err := openPartForStream(partPath, opts, digest)
	if err != nil {
		return 0, "", err
	}

	// countingWriter aborts if the total size exceeds the cap; this defends
	// against downloads with no (or a lying) Content-Length header. The MD5 is
	// updated in lockstep with the bytes written to the file.
	cw := &countingWriter{w: io.MultiWriter(f, digest), limit: c.maxDownloadBytes, written: startSize}
	// progressWriter reports throttled progress over the whole file: seed done
	// with the bytes already on disk so a resumed download reports absolute totals.
	pw := &progressWriter{w: cw, progress: opts.progress, total: opts.total, done: startSize, lastAt: time.Now(), lastDone: startSize}
	streamed, copyErr := io.Copy(pw, body)
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		// An oversized transfer can never succeed, so drop the partial; any other
		// (transient) failure keeps it so a later call can resume.
		if errors.Is(copyErr, errDownloadTooLarge) {
			os.Remove(partPath)
		}
		return 0, "", fmt.Errorf("writing file: %w", errors.Join(copyErr, closeErr))
	}
	if opts.contentLength > 0 && streamed != opts.contentLength {
		// Short read: keep the partial so a later call can resume from here.
		return 0, "", fmt.Errorf("truncated download: got %d of %d bytes", streamed, opts.contentLength)
	}
	pw.emitFinal() // report completion (done == total) regardless of throttle
	// MD5 verification is conditional: only sources keyed by md5 request it. The
	// size cap, HTML sniff, resume and atomic rename apply to every source.
	sum := hex.EncodeToString(digest.Sum(nil))
	if opts.verify && !strings.EqualFold(sum, wantMD5) {
		os.Remove(partPath) // corrupt or tampered: the partial is useless, discard it
		return 0, "", fmt.Errorf("%w: got %s, want %s", errIntegrityCheckFailed, sum, wantMD5)
	}
	size = startSize + streamed
	// The digest is of the bytes just downloaded, so a collision is resolved by
	// what this file IS rather than by what was requested.
	saved, uerr := uniqueDest(dest, size, sum)
	if uerr != nil {
		return 0, "", uerr // content is valid; keep the partial so a retry can rename it
	}
	if rerr := os.Rename(partPath, saved); rerr != nil {
		return 0, "", rerr // content is valid; keep the partial so a retry can rename it
	}
	return size, saved, nil
}

// looksLikeHTML reports whether b (a sniffed body header) begins, after trimming
// leading ASCII whitespace, with an HTML document marker.
func looksLikeHTML(b []byte) bool {
	trimmed := bytes.TrimLeft(b, " \t\r\n\f\v")
	lower := bytes.ToLower(trimmed)
	return bytes.HasPrefix(lower, []byte("<!doctype html")) ||
		bytes.HasPrefix(lower, []byte("<html")) ||
		bytes.HasPrefix(lower, []byte("<!--"))
}

// filenameFromDisposition extracts the filename parameter from a
// Content-Disposition header, returning "" when the header is absent, malformed
// or carries no filename. The value is the mirror's raw claim and is neither
// trusted nor sanitized here; chooseFileName decides what to do with it.
func filenameFromDisposition(header string) string {
	if header == "" {
		return ""
	}
	_, params, err := mime.ParseMediaType(header)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(params["filename"])
}
