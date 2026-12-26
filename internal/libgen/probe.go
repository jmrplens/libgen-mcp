package libgen

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/jmrplens/libgen-mcp/v2/internal/mirrors"
)

// mirrorProbeQuery is the fixed, innocuous search term every mirror liveness
// probe asks for. It is deliberately a term the catalog holds many records for,
// so a healthy mirror returns a parseable results page with an md5 whose
// download route can be checked in the same probe.
const mirrorProbeQuery = "golang"

// ProbeMirror hears one mirror's search and download routes and records the
// outcome in the client's health table. It returns the full result including
// why the probe failed. A mirror is healthy only when the search page answers
// 200 and parses with the same parser the search tool uses, and — when that
// page carries an md5 — the download route returns an ads.php page with a
// get.php link.
func (c *Client) ProbeMirror(ctx context.Context, base string) (res mirrors.ProbeResult) {
	res.Mirror = base
	parent := ctx
	start := time.Now()
	if c.probeTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.probeTimeout)
		defer cancel()
	}
	defer func() {
		res.Latency = time.Since(start)
		// A probe abandoned because the caller canceled the loop (shutdown) says
		// nothing about the mirror, so it is not recorded as a failed probe.
		if parent.Err() != nil {
			return
		}
		c.recordProbeResult(res)
	}()

	body, err := c.probeGet(ctx, base, "/index.php", SearchParams{Query: mirrorProbeQuery}.values())
	if err != nil {
		res.Err = fmt.Errorf("search: %w", err)
		return res
	}
	page, err := ParseSearch(bytes.NewReader(body), base)
	if err != nil {
		res.Err = fmt.Errorf("search parse: %w", err)
		return res
	}
	res.SearchOK = true
	md5 := probeMD5(page)
	if md5 == "" {
		// The search route answered and parsed, but there was no record to
		// exercise the download route with; search health is the whole verdict.
		res.Healthy = true
		return res
	}
	res.DownloadChecked = true
	ads, err := c.probeGet(ctx, base, "/ads.php", url.Values{"md5": {md5}})
	if err != nil {
		res.Err = fmt.Errorf("download route: %w", err)
		return res
	}
	if _, err := ExtractGetLink(ads); err != nil {
		res.Err = fmt.Errorf("download route: %w", err)
		return res
	}
	res.DownloadOK = true
	res.Healthy = true
	return res
}

// probeMD5 returns the first usable md5 in a parsed probe search page.
func probeMD5(page *SearchPage) string {
	for _, r := range page.Results {
		if r.MD5 != "" {
			return r.MD5
		}
	}
	return ""
}

// probeGet runs one probe request against base, honoring the shared rate
// limiter and the client's guarded HTTP client.
func (c *Client) probeGet(ctx context.Context, base, path string, q url.Values) ([]byte, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	u := base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", base, err)
	}
	req.Header.Set("User-Agent", userAgent())
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", base, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodySize))
	if readErr != nil {
		return nil, fmt.Errorf("%s: %w", base, readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d", base, resp.StatusCode)
	}
	return data, nil
}

// recordProbeResult stores a probe outcome and logs state changes.
func (c *Client) recordProbeResult(res mirrors.ProbeResult) {
	previous := c.health.RecordProbe(res)
	state := mirrors.MirrorUnhealthy
	if res.Healthy {
		state = mirrors.MirrorHealthy
	}
	if previous != state {
		if res.Healthy {
			slog.Info("mirror healthy", "mirror", res.Mirror, "latency", res.Latency,
				"search_ok", res.SearchOK, "download_checked", res.DownloadChecked, "download_ok", res.DownloadOK)
		} else {
			slog.Warn("mirror unhealthy", "mirror", res.Mirror, "latency", res.Latency, "error", res.Err)
		}
		return
	}
	slog.Debug("mirror probe", "mirror", res.Mirror, "healthy", res.Healthy,
		"search_ok", res.SearchOK, "download_checked", res.DownloadChecked,
		"download_ok", res.DownloadOK, "latency", res.Latency)
}

// recordMirrorRequest stores the outcome of a real mirror request and logs a
// state change. responded is false only for a transient failure; a permanent
// 4xx means the host answered and counts as reachable.
func (c *Client) recordMirrorRequest(base string, responded bool, latency time.Duration, err error) {
	previous := c.health.RecordRequest(base, responded, latency, err)
	state := mirrors.MirrorUnhealthy
	if responded {
		state = mirrors.MirrorHealthy
	}
	if previous == state {
		return
	}
	if responded {
		slog.Info("mirror healthy", "mirror", base, "source", "request", "latency", latency)
	} else {
		slog.Warn("mirror unhealthy", "mirror", base, "source", "request", "latency", latency, "error", err)
	}
}

// ProbeMirrors probes every candidate mirror once and returns the results in
// ranked order. Each result is also recorded in the client's health table.
func (c *Client) ProbeMirrors(ctx context.Context) []mirrors.ProbeResult {
	list := c.health.Rank(c.mirrors.Mirrors(ctx))
	results := make([]mirrors.ProbeResult, 0, len(list))
	for _, base := range list {
		if ctx.Err() != nil {
			break
		}
		results = append(results, c.ProbeMirror(ctx, base))
	}
	return results
}

// probeAll runs one pass over every candidate and discards the results, which
// ProbeMirror has already recorded.
func (c *Client) probeAll(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	for _, base := range c.health.Rank(c.mirrors.Mirrors(ctx)) {
		if ctx.Err() != nil {
			return
		}
		c.ProbeMirror(ctx, base)
	}
}

// StartMirrorProbe starts the background liveness probe when
// LIBGEN_MCP_MIRROR_PROBE_INTERVAL is positive. It runs one prompt full pass so
// a fresh server learns which mirrors are live, then refreshes one mirror per
// stagger step (interval / candidate count) so the steady-state load is spread
// across the interval. Normal use starts the loop lazily on the first mirror
// request; this method is for starting it explicitly with a chosen context.
// Calling it again replaces the previous loop; [Client.Close] and canceling ctx
// both stop it. A non-positive interval disables the probe.
func (c *Client) StartMirrorProbe(ctx context.Context) {
	if c.probeInterval <= 0 || ctx.Err() != nil {
		return
	}
	c.stopMirrorProbe()
	probeCtx, cancel := context.WithCancel(ctx)
	c.probeMu.Lock()
	c.probeCancel = cancel
	c.probeMu.Unlock()
	go c.runMirrorProbe(probeCtx)
}

// ensureMirrorProbeStarted starts the background probe on the first mirror
// operation when it is not already running. Lazy start keeps an idle server
// from querying the mirror catalog before anyone asks it anything, and keeps a
// process that never serves a request (or a test binary) off the network. Its
// lifetime is bounded by [Client.Close].
func (c *Client) ensureMirrorProbeStarted() {
	if c.probeInterval <= 0 {
		return
	}
	c.probeMu.Lock()
	if c.probeCancel != nil {
		c.probeMu.Unlock()
		return
	}
	probeCtx, cancel := context.WithCancel(context.Background())
	c.probeCancel = cancel
	c.probeMu.Unlock()
	go c.runMirrorProbe(probeCtx)
}

// stopMirrorProbe cancels the background probe loop, if one is running.
func (c *Client) stopMirrorProbe() {
	c.probeMu.Lock()
	cancel := c.probeCancel
	c.probeCancel = nil
	c.probeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// runMirrorProbe is the background probe loop.
func (c *Client) runMirrorProbe(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	c.probeAll(ctx)
	for {
		if ctx.Err() != nil {
			return
		}
		list := c.health.Rank(c.mirrors.Mirrors(ctx))
		if len(list) == 0 {
			if !sleepContext(ctx, c.probeInterval) {
				return
			}
			continue
		}
		step := c.probeInterval / time.Duration(len(list))
		if step <= 0 {
			step = time.Millisecond
		}
		for _, base := range list {
			if !sleepContext(ctx, step) {
				return
			}
			c.ProbeMirror(ctx, base)
		}
	}
}

// sleepContext waits d or until ctx is canceled, reporting whether the wait
// completed.
func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
