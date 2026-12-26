package mirrors

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// TestHealthRankOrdersLiveFirst verifies healthy mirrors stay in input order,
// unknown mirrors follow, and unhealthy mirrors come last.
func TestHealthRankOrdersLiveFirst(t *testing.T) {
	h := NewHealth()
	h.RecordProbe(ProbeResult{Mirror: "https://a", Healthy: true, SearchOK: true})
	h.RecordProbe(ProbeResult{Mirror: "https://c", Healthy: false, SearchOK: false, Err: errors.New("down")})
	list := []string{"https://c", "https://b", "https://a"}

	got := h.Rank(list)
	want := []string{"https://a", "https://b", "https://c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Rank() = %v, want %v", got, want)
	}
	if healthy, unhealthy, unknown, total := h.Counts(); healthy != 1 || unhealthy != 1 || unknown != 1 || total != 3 {
		t.Errorf("Counts() = %d,%d,%d,%d, want 1,1,1,3", healthy, unhealthy, unknown, total)
	}
}

// TestHealthAllUnhealthyAndBest verifies the fail-fast predicate and the choice
// of the most recently successful candidate.
func TestHealthAllUnhealthyAndBest(t *testing.T) {
	h := NewHealth()
	h.RecordRequest("https://a", false, time.Millisecond, errors.New("timeout"))
	if !h.AllUnhealthy([]string{"https://a"}) {
		t.Fatal("AllUnhealthy() = false for an unhealthy mirror")
	}
	if h.AllUnhealthy([]string{"https://a", "https://b"}) {
		t.Fatal("AllUnhealthy() = true with an unknown candidate")
	}
	if h.AllUnhealthy(nil) {
		t.Fatal("AllUnhealthy(nil) = true, want false")
	}
	if got := h.Best([]string{"https://a", "https://b"}); got != "https://a" {
		t.Errorf("Best() = %q without a success, want the first candidate", got)
	}

	h.RecordRequest("https://a", false, time.Millisecond, errors.New("timeout"))
	time.Sleep(time.Millisecond)
	h.RecordRequest("https://b", false, time.Millisecond, errors.New("timeout"))
	time.Sleep(time.Millisecond)
	h.RecordRequest("https://a", true, time.Millisecond, nil)
	// A later success on b makes b the best; a later success on a makes a best.
	time.Sleep(time.Millisecond)
	h.RecordRequest("https://b", true, time.Millisecond, nil)
	if got := h.Best([]string{"https://a", "https://b"}); got != "https://b" {
		t.Errorf("Best() = %q, want https://b (most recent success)", got)
	}
}

// TestHealthRecordProbeAndRequest verifies state transitions and snapshots.
func TestHealthRecordProbeAndRequest(t *testing.T) {
	h := NewHealth()
	prev := h.RecordProbe(ProbeResult{Mirror: "https://a", Healthy: true, SearchOK: true, DownloadChecked: true, DownloadOK: true, Latency: 5 * time.Millisecond})
	if prev != MirrorUnknown {
		t.Errorf("previous state = %q, want unknown", prev)
	}
	st := h.Status("https://a")
	if st.Health != MirrorHealthy || !st.SearchOK || !st.DownloadChecked || !st.DownloadOK || st.LastProbe.IsZero() || st.LastSuccess.IsZero() || st.Latency != 5*time.Millisecond {
		t.Errorf("Status() = %+v, want a healthy probed entry", st)
	}

	prev = h.RecordRequest("https://a", false, 2*time.Millisecond, errors.New("boom"))
	if prev != MirrorHealthy {
		t.Errorf("previous state = %q, want healthy", prev)
	}
	st = h.Status("https://a")
	if st.Health != MirrorUnhealthy || st.LastError != "boom" || st.Latency != 2*time.Millisecond {
		t.Errorf("Status() after failure = %+v, want unhealthy with error", st)
	}
	// A permanent response proves the mirror is alive and clears the error.
	h.RecordRequest("https://a", true, 3*time.Millisecond, nil)
	if st := h.Status("https://a"); st.Health != MirrorHealthy || st.LastError != "" {
		t.Errorf("Status() after response = %+v, want healthy with no error", st)
	}

	snap := h.Snapshot([]string{"https://a", "https://missing"})
	if len(snap) != 2 || snap[0].Health != MirrorHealthy || snap[1].Health != MirrorUnknown {
		t.Errorf("Snapshot() = %+v, want healthy then unknown", snap)
	}
}
