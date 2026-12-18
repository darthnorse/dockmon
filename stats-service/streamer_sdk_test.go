package main

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"
)

const fakeStatsContainerID = "abcdef012345"

func statsSampleWire(preCPU, cpu, preSystem, system uint64, onlineCPUs uint32) map[string]any {
	return map[string]any{
		"read":    "2026-12-10T10:00:01Z",
		"preread": "2026-12-10T10:00:00Z",
		"cpu_stats": map[string]any{
			"cpu_usage":        map[string]any{"total_usage": cpu},
			"system_cpu_usage": system,
			"online_cpus":      onlineCPUs,
		},
		"precpu_stats": map[string]any{
			"cpu_usage":        map[string]any{"total_usage": preCPU},
			"system_cpu_usage": preSystem,
			"online_cpus":      onlineCPUs,
		},
		"memory_stats": map[string]any{
			"usage": 300 << 20,
			"limit": 1 << 30,
			"stats": map[string]uint64{"inactive_file": 100 << 20},
		},
		"networks": map[string]any{
			"eth0": map[string]any{"rx_bytes": 1000, "tx_bytes": 500},
		},
	}
}

func startStatsStream(t *testing.T, d *fakeDockerDaemon, hostID string) (*StreamManager, *StatsCache) {
	t.Helper()
	cache := NewStatsCache()
	sm := NewStreamManager(cache)
	if err := sm.AddDockerHost(hostID, "fake-host", d.addr(), "", "", ""); err != nil {
		t.Fatalf("AddDockerHost: %v", err)
	}
	t.Cleanup(sm.StopAllStreams)
	if err := sm.StartStream(context.Background(), fakeStatsContainerID, "web", hostID); err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	return sm, cache
}

func cachedCPU(cache *StatsCache, hostID string) (float64, bool) {
	s, ok := cache.GetContainerStats(fakeStatsContainerID, hostID)
	if !ok {
		return 0, false
	}
	return s.CPUPercent, true
}

func TestStatsStream_ConsumesMultipleSamplesFromOneStreamingRequest(t *testing.T) {
	t.Parallel()
	const system = uint64(10_000_000_000)
	samples := []struct {
		wire    map[string]any
		wantCPU float64
	}{
		{statsSampleWire(0, 1_000_000_000, 0, system, 4), 40},
		{statsSampleWire(1_000_000_000, 3_500_000_000, system, 2*system, 4), 100},
		{statsSampleWire(3_500_000_000, 3_833_333_333, 2*system, 3*system, 2), 6.7},
	}
	acks := make(chan struct{})
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.stats = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			enc, flush := startJSONStream(w)
			for _, s := range samples {
				_ = enc.Encode(s.wire)
				flush()
				select {
				case <-acks:
				case <-r.Context().Done():
					return
				case <-done:
					return
				}
			}
			blockUntilGone(r, done)
		}
	})
	hostID := "host-stats-multi"
	_, cache := startStatsStream(t, d, hostID)

	for i, s := range samples {
		awaitCondition(t, 3*time.Second, func() bool {
			cpu, ok := cachedCPU(cache, hostID)
			return ok && cpu == s.wantCPU
		}, "sample "+strconv.Itoa(i)+" CPU in cache")
		acks <- struct{}{}
	}

	got, _ := cache.GetContainerStats(fakeStatsContainerID, hostID)
	if got.MemoryUsage != 200<<20 || got.MemoryLimit != 1<<30 || got.MemoryPercent != 19.5 {
		t.Fatalf("memory = usage %d limit %d pct %v, want working set 200MiB of 1GiB at 19.5%%",
			got.MemoryUsage, got.MemoryLimit, got.MemoryPercent)
	}
	if got.NetworkRx != 1000 || got.NetworkTx != 500 {
		t.Fatalf("network = rx %d tx %d, want 1000/500", got.NetworkRx, got.NetworkTx)
	}

	reqs := d.requests("/stats")
	if len(reqs) != 1 {
		t.Fatalf("stats requests = %d, want 1 streaming request for all samples", len(reqs))
	}
	req := reqs[0]
	t.Logf("stats request: %s %s?%s Accept=%q", req.method, req.path, req.raw, req.header.Get("Accept"))
	if req.method != http.MethodGet || req.path != "/v1.43/containers/"+fakeStatsContainerID+"/stats" {
		t.Fatalf("stats request = %s %s, want GET /v1.43/containers/%s/stats", req.method, req.path, fakeStatsContainerID)
	}
	if stream, err := strconv.ParseBool(req.query.Get("stream")); err != nil || !stream {
		t.Fatalf("stream query = %q, want a true value", req.query.Get("stream"))
	}
	if oneShot := req.query.Get("one-shot"); oneShot != "" {
		if v, err := strconv.ParseBool(oneShot); err != nil || v {
			t.Fatalf("one-shot query = %q, want absent or false", oneShot)
		}
	}
}

func TestStatsStream_StopUnblocksBlockedReadWithoutReconnect(t *testing.T) {
	t.Parallel()
	disconnected := make(chan time.Time, 1)
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.stats = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			enc, flush := startJSONStream(w)
			_ = enc.Encode(statsSampleWire(0, 1_000_000_000, 0, 10_000_000_000, 4))
			flush()
			select {
			case <-r.Context().Done():
				disconnected <- time.Now()
			case <-done:
			}
		}
	})
	hostID := "host-stats-stop"
	sm, cache := startStatsStream(t, d, hostID)

	awaitCondition(t, 3*time.Second, func() bool { _, ok := cachedCPU(cache, hostID); return ok }, "first sample cached")
	stoppedAt := time.Now()
	sm.StopStream(fakeStatsContainerID, hostID)

	select {
	case at := <-disconnected:
		t.Logf("blocked stats read released %v after stop", at.Sub(stoppedAt))
	case <-time.After(time.Second):
		t.Fatal("StopStream did not release the blocked stats read")
	}
	d.assertQuiet(t, "/stats", 1, 2*time.Second)
}

func TestStatsStream_ReconnectsAtMostOncePerSecondAfterEOF(t *testing.T) {
	t.Parallel()
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.stats = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			enc, flush := startJSONStream(w)
			_ = enc.Encode(statsSampleWire(0, 1_000_000_000, 0, 10_000_000_000, 4))
			flush()
		}
	})
	_, cache := startStatsStream(t, d, "host-stats-eof")

	reqs := d.waitForRequests(t, "/stats", 3, 5*time.Second)
	gaps := requestGaps(reqs[:3])
	t.Logf("EOF reconnect gaps: %v", gaps)
	for _, g := range gaps {
		if g < 900*time.Millisecond {
			t.Fatalf("EOF reconnect gaps = %v, want each >= ~1s", gaps)
		}
	}
	if n := countWithin(reqs, reqs[0].at, 2*time.Second); n > 2 {
		t.Fatalf("%d stats requests within 2s of the first, want <= 2", n)
	}
	if _, ok := cachedCPU(cache, "host-stats-eof"); !ok {
		t.Fatal("sample before EOF was not cached")
	}
}

func TestStatsStream_NotFoundEndsTheStream(t *testing.T) {
	t.Parallel()
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.stats = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			writeDockerError(w, http.StatusNotFound, "No such container: "+fakeStatsContainerID)
		}
	})
	hostID := "host-stats-404"
	sm, cache := startStatsStream(t, d, hostID)

	d.waitForRequests(t, "/stats", 1, 3*time.Second)
	awaitCondition(t, 2*time.Second, func() bool { return sm.GetStreamCount() == 0 }, "the stream to be forgotten after a 404")
	d.assertQuiet(t, "/stats", 1, 2500*time.Millisecond)
	if _, ok := cachedCPU(cache, hostID); ok {
		t.Fatal("404 produced a cached sample")
	}

	if err := sm.StartStream(context.Background(), fakeStatsContainerID, "web", hostID); err != nil {
		t.Fatalf("StartStream after 404: %v", err)
	}
	d.waitForRequests(t, "/stats", 2, 3*time.Second)
}

func TestStatsStream_NotFoundAfterEOFEndsTheStream(t *testing.T) {
	t.Parallel()
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.stats = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			if call > 1 {
				writeDockerError(w, http.StatusNotFound, "No such container: "+fakeStatsContainerID)
				return
			}
			enc, flush := startJSONStream(w)
			_ = enc.Encode(statsSampleWire(0, 1_000_000_000, 0, 10_000_000_000, 4))
			flush()
		}
	})
	hostID := "host-stats-eof-404"
	sm, cache := startStatsStream(t, d, hostID)

	d.waitForRequests(t, "/stats", 2, 4*time.Second)
	awaitCondition(t, 2*time.Second, func() bool { return sm.GetStreamCount() == 0 }, "the stream to be forgotten after a 404")
	if _, ok := cachedCPU(cache, hostID); ok {
		t.Fatal("stats of a removed container stayed cached")
	}
	d.assertQuiet(t, "/stats", 2, 2500*time.Millisecond)
}

func TestStatsStream_StopDuringBackoffDoesNotReconnect(t *testing.T) {
	t.Parallel()
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.stats = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			writeDockerError(w, http.StatusInternalServerError, "daemon unavailable")
		}
	})
	hostID := "host-stats-stop-backoff"
	sm, _ := startStatsStream(t, d, hostID)

	d.waitForRequests(t, "/stats", 1, 3*time.Second)
	sm.StopStream(fakeStatsContainerID, hostID)
	d.assertQuiet(t, "/stats", 1, 2500*time.Millisecond)
}
