package driver

import (
	"errors"
	"testing"
	"time"
)

func TestVFSProbeStuckFor(t *testing.T) {
	now := time.Now()
	started := now.Add(-10 * time.Minute)
	tests := []struct {
		name         string
		progressAt   time.Time
		refreshing   bool
		refreshEnded time.Time
		want         time.Duration
	}{
		{"no refresh, no progress: blocked since it started", time.Time{}, false, time.Time{}, 10 * time.Minute},
		{"refresh before the probe changes nothing", time.Time{}, false, now.Add(-time.Hour), 10 * time.Minute},
		{"refresh in flight: not stuck however long", time.Time{}, true, time.Time{}, 0},
		{"refresh just ended: the clock restarts", time.Time{}, false, now.Add(-30 * time.Second), 30 * time.Second},
		{"listing progressed: the clock restarts", now.Add(-30 * time.Second), false, time.Time{}, 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &vfsProbe{started: started, progressAt: tt.progressAt}
			if got := p.stuckFor(tt.refreshing, tt.refreshEnded, now); got != tt.want {
				t.Errorf("stuckFor() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVFSProbeNoteListing(t *testing.T) {
	now := time.Now()
	p := &vfsProbe{started: now.Add(-time.Minute)}

	p.noteListing(1000, now)
	if !p.progressAt.IsZero() {
		t.Fatal("first sample counted as progress; it is only a baseline")
	}
	p.noteListing(1000, now.Add(30*time.Second))
	if !p.progressAt.IsZero() {
		t.Fatal("flat count counted as progress")
	}
	at := now.Add(time.Minute)
	p.noteListing(2000, at)
	if !p.progressAt.Equal(at) {
		t.Fatalf("growth not recorded: progressAt = %v, want %v", p.progressAt, at)
	}
	p.noteListing(10, now.Add(90*time.Second))
	if !p.progressAt.Equal(at) || p.listed != 10 {
		t.Errorf("a count reset must rebaseline without counting as progress: progressAt=%v listed=%d",
			p.progressAt, p.listed)
	}
}

func TestMountVFSResponsive(t *testing.T) {
	const path = "/globalmount"
	newNS := func(t *testing.T) *NodeServer {
		stubRefresh(t, false, time.Time{})
		stubListed(t, 0, false)
		return &NodeServer{s3SyncMgr: NewS3SyncManager()}
	}
	parked := func(ns *NodeServer, p *vfsProbe) { ns.vfsProbesInFlight.Store(path, p) }
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }

	t.Run("a probe parked past the threshold is a wedge", func(t *testing.T) {
		ns := newNS(t)
		parked(ns, &vfsProbe{started: ago(vfsProbeStuckAfter + time.Second)})
		if ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe blocked past vfsProbeStuckAfter reported healthy")
		}
	})

	t.Run("a probe parked under the threshold is slow, not wedged", func(t *testing.T) {
		ns := newNS(t)
		parked(ns, &vfsProbe{started: ago(time.Minute)})
		if !ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe blocked for 1m reported unresponsive")
		}
	})

	t.Run("probe result decides a fresh check", func(t *testing.T) {
		newNS(t)
		orig := probeMountReadsFn
		t.Cleanup(func() { probeMountReadsFn = orig })

		probeMountReadsFn = func(string) error { return errors.New("EIO") }
		if (&NodeServer{s3SyncMgr: NewS3SyncManager()}).mountVFSResponsive(path, "pv-1") {
			t.Error("failing probe reported healthy")
		}
		probeMountReadsFn = func(string) error { return nil }
		if !(&NodeServer{s3SyncMgr: NewS3SyncManager()}).mountVFSResponsive(path, "pv-1") {
			t.Error("passing probe reported unresponsive")
		}
	})

	// The reported bug: a probe listing a cold 256k-entry directory from S3
	// for minutes was flagged wedged and the mount aborted.
	t.Run("listing still progressing: not wedged", func(t *testing.T) {
		ns := newNS(t)
		parked(ns, &vfsProbe{started: ago(10 * time.Minute), listed: 100_000, sampled: true})
		stubListed(t, 101_000, true)
		if !ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe parked behind a progressing listing reported wedged")
		}
	})

	t.Run("listing stalled past the threshold: wedged", func(t *testing.T) {
		ns := newNS(t)
		parked(ns, &vfsProbe{
			started: ago(10 * time.Minute), progressAt: ago(vfsProbeStuckAfter + time.Second),
			listed: 100_000, sampled: true,
		})
		stubListed(t, 100_000, true)
		if ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe parked behind a stalled listing reported healthy")
		}
	})

	t.Run("progress cannot excuse a probe past the ceiling", func(t *testing.T) {
		ns := newNS(t)
		parked(ns, &vfsProbe{started: ago(vfsProbeGiveUpAfter + time.Second), listed: 100, sampled: true})
		stubListed(t, 200, true)
		if ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe past vfsProbeGiveUpAfter reported healthy because the node-wide count moved")
		}
	})

	t.Run("refresh in flight", func(t *testing.T) {
		ns := newNS(t)
		stubRefresh(t, true, time.Time{})
		orig := probeMountReadsFn
		t.Cleanup(func() { probeMountReadsFn = orig })
		probeMountReadsFn = func(string) error {
			t.Error("probe started while the refresh lists the same directories")
			return nil
		}

		if !ns.mountVFSResponsive(path, "pv-1") {
			t.Error("no probe in flight: reported unresponsive during a refresh")
		}
		parked(ns, &vfsProbe{started: ago(10 * time.Minute)})
		if !ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe parked behind an in-flight refresh reported wedged")
		}
	})

	t.Run("refresh ended: the probe gets a fresh window", func(t *testing.T) {
		ns := newNS(t)
		parked(ns, &vfsProbe{started: ago(10 * time.Minute)})

		stubRefresh(t, false, ago(30*time.Second))
		if !ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe flagged 30s after the refresh it was parked behind ended")
		}
		stubRefresh(t, false, ago(vfsProbeStuckAfter+time.Second))
		if ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe still blocked past vfsProbeStuckAfter after the refresh ended reported healthy")
		}
	})
}

// One core/stats call serves every probe checked within a tick.
func TestListedEntriesMemoized(t *testing.T) {
	calls := 0
	orig := listedEntriesFn
	t.Cleanup(func() { listedEntriesFn = orig })
	listedEntriesFn = func(time.Duration) (int64, bool) { calls++; return int64(calls), true }

	ns := &NodeServer{}
	ns.listedEntries()
	ns.listedEntries()
	if calls != 1 {
		t.Fatalf("core/stats called %d times within one tick, want 1", calls)
	}
	ns.listedSample.at = time.Now().Add(-listedSampleMaxAge - time.Second)
	if n, _ := ns.listedEntries(); n != 2 || calls != 2 {
		t.Errorf("stale sample reused: n=%d calls=%d", n, calls)
	}
}

func stubRefresh(t *testing.T, inFlight bool, lastEnded time.Time) {
	t.Helper()
	orig := dirCacheRefreshFn
	t.Cleanup(func() { dirCacheRefreshFn = orig })
	dirCacheRefreshFn = func(*S3SyncManager, string) (bool, time.Time) { return inFlight, lastEnded }
}

func stubListed(t *testing.T, n int64, ok bool) {
	t.Helper()
	orig := listedEntriesFn
	t.Cleanup(func() { listedEntriesFn = orig })
	listedEntriesFn = func(time.Duration) (int64, bool) { return n, ok }
}
