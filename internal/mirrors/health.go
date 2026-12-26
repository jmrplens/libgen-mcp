package mirrors

import (
	"sync"
	"time"
)

// MirrorHealth is the last known liveness of a mirror.
type MirrorHealth string

const (
	// MirrorUnknown means the mirror has not been probed or contacted yet.
	MirrorUnknown MirrorHealth = "unknown"
	// MirrorHealthy means the last probe or request showed the mirror serving
	// the catalog (a permanent 4xx still proves the host answered).
	MirrorHealthy MirrorHealth = "healthy"
	// MirrorUnhealthy means the last probe or request failed transiently.
	MirrorUnhealthy MirrorHealth = "unhealthy"
)

// ProbeResult is the outcome of probing one mirror's search and download routes.
type ProbeResult struct {
	// Mirror is the base URL that was probed.
	Mirror string
	// Healthy reports whether the mirror is usable: the search page parsed and,
	// when a sample md5 was available, the download route resolved.
	Healthy bool
	// SearchOK reports whether /index.php answered 200 and parsed.
	SearchOK bool
	// DownloadChecked reports whether the download-route check ran. It is false
	// when the probe search returned no result carrying an md5.
	DownloadChecked bool
	// DownloadOK reports whether /ads.php answered 200 with a get.php link.
	DownloadOK bool
	// Latency is the time the whole probe took.
	Latency time.Duration
	// Err is why the probe failed, nil when Healthy is true.
	Err error
}

// MirrorStatus is a snapshot of one mirror's health table entry.
type MirrorStatus struct {
	// Mirror is the base URL.
	Mirror string
	// Health is the last known state.
	Health MirrorHealth
	// LastProbe is when the mirror was last probed actively.
	LastProbe time.Time
	// LastSuccess is when the mirror last answered successfully (probe or request).
	LastSuccess time.Time
	// Latency is the most recent probe or request latency.
	Latency time.Duration
	// SearchOK, DownloadChecked and DownloadOK carry the last probe's detail.
	SearchOK        bool
	DownloadChecked bool
	DownloadOK      bool
	// LastError is the last failure message, empty when the last contact worked.
	LastError string
}

// healthEntry is one mirror's mutable state, guarded by Health.mu.
type healthEntry struct {
	health          MirrorHealth
	lastProbe       time.Time
	lastSuccess     time.Time
	latency         time.Duration
	searchOK        bool
	downloadChecked bool
	downloadOK      bool
	lastError       string
}

// Health tracks mirror liveness from active probes and real requests and ranks
// candidate mirrors so live ones are tried first.
type Health struct {
	mu         sync.Mutex
	entries    map[string]*healthEntry
	candidates []string
}

// NewHealth returns an empty health table in which every mirror is unknown.
func NewHealth() *Health {
	return &Health{entries: make(map[string]*healthEntry)}
}

// entryLocked returns base's entry, creating an unknown one when absent.
// Callers hold h.mu.
func (h *Health) entryLocked(base string) *healthEntry {
	e, ok := h.entries[base]
	if !ok {
		e = &healthEntry{health: MirrorUnknown}
		h.entries[base] = e
	}
	return e
}

// stateLocked returns base's health without creating an entry. Callers hold h.mu.
func (h *Health) stateLocked(base string) MirrorHealth {
	if e, ok := h.entries[base]; ok {
		return e.health
	}
	return MirrorUnknown
}

// RecordProbe stores the outcome of an active probe and returns the mirror's
// previous health state.
func (h *Health) RecordProbe(res ProbeResult) MirrorHealth {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entryLocked(res.Mirror)
	previous := e.health
	e.lastProbe = now
	e.latency = res.Latency
	e.searchOK = res.SearchOK
	e.downloadChecked = res.DownloadChecked
	e.downloadOK = res.DownloadOK
	if res.Err != nil {
		e.lastError = res.Err.Error()
	} else {
		e.lastError = ""
	}
	if res.Healthy {
		e.health = MirrorHealthy
		e.lastSuccess = now
	} else {
		e.health = MirrorUnhealthy
	}
	return previous
}

// RecordRequest updates base's health from a real request. responded must be
// true when the mirror answered (a success or a permanent 4xx, which proves the
// host is alive) and false for a transient failure. It returns the previous
// health state.
func (h *Health) RecordRequest(base string, responded bool, latency time.Duration, err error) MirrorHealth {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entryLocked(base)
	previous := e.health
	if latency > 0 {
		e.latency = latency
	}
	if responded {
		e.health = MirrorHealthy
		e.lastSuccess = now
		e.lastError = ""
	} else {
		e.health = MirrorUnhealthy
		if err != nil {
			e.lastError = err.Error()
		}
	}
	return previous
}

// Rank returns candidates ordered healthy first, then unknown, then unhealthy,
// preserving the input order within each group. It also remembers the candidate
// list so [Health.Counts] can report the current table.
func (h *Health) Rank(candidates []string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.candidates = append(h.candidates[:0], candidates...)
	out := make([]string, 0, len(candidates))
	for _, state := range []MirrorHealth{MirrorHealthy, MirrorUnknown, MirrorUnhealthy} {
		for _, base := range candidates {
			if h.stateLocked(base) == state {
				out = append(out, base)
			}
		}
	}
	return out
}

// AllUnhealthy reports whether every candidate is known to be unhealthy. An
// empty list, or a list containing an unknown mirror, returns false.
func (h *Health) AllUnhealthy(candidates []string) bool {
	if len(candidates) == 0 {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, base := range candidates {
		if h.stateLocked(base) != MirrorUnhealthy {
			return false
		}
	}
	return true
}

// Best returns the candidate most likely to answer: the one with the most recent
// successful contact, or the first candidate when none has succeeded yet. It
// returns an empty string for an empty list.
func (h *Health) Best(candidates []string) string {
	if len(candidates) == 0 {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	best := ""
	var bestAt time.Time
	for _, base := range candidates {
		e, ok := h.entries[base]
		if !ok || e.lastSuccess.IsZero() {
			continue
		}
		if best == "" || e.lastSuccess.After(bestAt) {
			best = base
			bestAt = e.lastSuccess
		}
	}
	if best != "" {
		return best
	}
	return candidates[0]
}

// Status returns a snapshot of base's entry.
func (h *Health) Status(base string) MirrorStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := MirrorStatus{Mirror: base, Health: MirrorUnknown}
	e, ok := h.entries[base]
	if !ok {
		return st
	}
	st.Health = e.health
	st.LastProbe = e.lastProbe
	st.LastSuccess = e.lastSuccess
	st.Latency = e.latency
	st.SearchOK = e.searchOK
	st.DownloadChecked = e.downloadChecked
	st.DownloadOK = e.downloadOK
	st.LastError = e.lastError
	return st
}

// Snapshot returns the status of every candidate, in the given order.
func (h *Health) Snapshot(candidates []string) []MirrorStatus {
	out := make([]MirrorStatus, 0, len(candidates))
	for _, base := range candidates {
		out = append(out, h.Status(base))
	}
	return out
}

// Counts reports how many of the last ranked candidate list are healthy,
// unhealthy and unknown, plus the total number of candidates.
func (h *Health) Counts() (healthy, unhealthy, unknown, total int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, base := range h.candidates {
		switch h.stateLocked(base) {
		case MirrorHealthy:
			healthy++
		case MirrorUnhealthy:
			unhealthy++
		default:
			unknown++
		}
	}
	return healthy, unhealthy, unknown, len(h.candidates)
}
