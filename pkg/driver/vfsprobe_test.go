package driver

import (
	"errors"
	"testing"
	"time"
)

func TestProbeStuckFor(t *testing.T) {
	now := time.Now()
	started := now.Add(-10 * time.Minute)
	tests := []struct {
		name         string
		refreshing   bool
		refreshEnded time.Time
		want         time.Duration
	}{
		{"no refresh: blocked since it started", false, time.Time{}, 10 * time.Minute},
		{"refresh before the probe changes nothing", false, now.Add(-time.Hour), 10 * time.Minute},
		{"refresh in flight: not stuck however long", true, time.Time{}, 0},
		{"refresh just ended: the clock restarts", false, now.Add(-30 * time.Second), 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := probeStuckFor(started, tt.refreshing, tt.refreshEnded, now); got != tt.want {
				t.Errorf("probeStuckFor() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMountVFSResponsive(t *testing.T) {
	const path = "/globalmount"
	newNS := func() *NodeServer { return &NodeServer{s3SyncMgr: NewS3SyncManager()} }

	t.Run("a probe parked past the threshold is a wedge", func(t *testing.T) {
		ns := newNS()
		ns.vfsProbesInFlight.Store(path, time.Now().Add(-vfsProbeStuckAfter-time.Second))
		if ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe blocked past vfsProbeStuckAfter reported healthy")
		}
	})

	t.Run("a probe parked under the threshold is slow, not wedged", func(t *testing.T) {
		ns := newNS()
		ns.vfsProbesInFlight.Store(path, time.Now().Add(-time.Minute))
		if !ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe blocked for 1m reported unresponsive")
		}
	})

	t.Run("probe result decides a fresh check", func(t *testing.T) {
		orig := probeMountReadsFn
		t.Cleanup(func() { probeMountReadsFn = orig })

		probeMountReadsFn = func(string) error { return errors.New("EIO") }
		if newNS().mountVFSResponsive(path, "pv-1") {
			t.Error("failing probe reported healthy")
		}
		probeMountReadsFn = func(string) error { return nil }
		if !newNS().mountVFSResponsive(path, "pv-1") {
			t.Error("passing probe reported unresponsive")
		}
	})

	// The reported bug: after a re-mount, a probe listing a huge cold directory
	// behind the refresh was flagged wedged and the mount aborted.
	t.Run("refresh in flight", func(t *testing.T) {
		stubRefresh(t, true, time.Time{})
		orig := probeMountReadsFn
		t.Cleanup(func() { probeMountReadsFn = orig })
		probeMountReadsFn = func(string) error {
			t.Error("probe started while the refresh lists the same directories")
			return nil
		}

		ns := newNS()
		if !ns.mountVFSResponsive(path, "pv-1") {
			t.Error("no probe in flight: reported unresponsive during a refresh")
		}
		ns.vfsProbesInFlight.Store(path, time.Now().Add(-10*time.Minute))
		if !ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe parked behind an in-flight refresh reported wedged")
		}
	})

	t.Run("refresh ended: the probe gets a fresh window", func(t *testing.T) {
		ns := newNS()
		ns.vfsProbesInFlight.Store(path, time.Now().Add(-10*time.Minute))

		stubRefresh(t, false, time.Now().Add(-30*time.Second))
		if !ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe flagged 30s after the refresh it was parked behind ended")
		}
		stubRefresh(t, false, time.Now().Add(-vfsProbeStuckAfter-time.Second))
		if ns.mountVFSResponsive(path, "pv-1") {
			t.Error("probe still blocked past vfsProbeStuckAfter after the refresh ended reported healthy")
		}
	})
}

func stubRefresh(t *testing.T, inFlight bool, lastEnded time.Time) {
	t.Helper()
	orig := dirCacheRefreshFn
	t.Cleanup(func() { dirCacheRefreshFn = orig })
	dirCacheRefreshFn = func(*S3SyncManager, string) (bool, time.Time) { return inFlight, lastEnded }
}
