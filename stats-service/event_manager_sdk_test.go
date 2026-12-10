package main

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"
)

const fakeContainerFullID = "0123456789ab0123456789ab0123456789ab0123456789ab0123456789abcdef"

func containerEventWire(action, name string, ts int64) map[string]any {
	return map[string]any{
		"Type":   "container",
		"Action": action,
		"Actor": map[string]any{
			"ID":         fakeContainerFullID,
			"Attributes": map[string]string{"name": name, "image": "nginx:1.27"},
		},
		"scope":    "local",
		"time":     ts,
		"timeNano": ts * int64(time.Second),
	}
}

func startEventManager(t *testing.T, d *fakeDockerDaemon, hostID string) (*EventManager, *EventCache) {
	t.Helper()
	cache := NewEventCache(100)
	em := NewEventManager(NewEventBroadcaster(), cache)
	if err := em.AddHost(hostID, "fake-host", d.addr(), "", "", ""); err != nil {
		t.Fatalf("AddHost: %v", err)
	}
	t.Cleanup(em.StopAll)
	return em, cache
}

func TestEventStream_ForwardsEventsThenReconnectsOnceAfterCleanEOF(t *testing.T) {
	t.Parallel()
	const ts = int64(1700000000)
	actions := []string{"create", "start", "die"}
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.events = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			enc, flush := startJSONStream(w)
			if call > 1 {
				blockUntilGone(r, done)
				return
			}
			for i, a := range actions {
				_ = enc.Encode(containerEventWire(a, "web", ts+int64(i)))
				flush()
			}
		}
	})
	hostID := "host-events-eof"
	_, cache := startEventManager(t, d, hostID)

	awaitCondition(t, 3*time.Second, func() bool { return len(cache.GetRecentEvents(hostID, 0)) == len(actions) },
		"events forwarded to cache")
	got := cache.GetRecentEvents(hostID, 0)
	for i, a := range actions {
		want := DockerEvent{
			Action:        a,
			ContainerID:   fakeContainerFullID[:12],
			ContainerName: "web",
			Image:         "nginx:1.27",
			HostID:        hostID,
			Timestamp:     time.Unix(ts+int64(i), 0).Format(time.RFC3339),
			Attributes:    map[string]string{"name": "web", "image": "nginx:1.27"},
		}
		if !reflect.DeepEqual(got[i], want) {
			t.Fatalf("event %d = %+v, want %+v", i, got[i], want)
		}
	}

	reqs := d.waitForRequests(t, "/events", 2, 3*time.Second)
	if gap := reqs[1].at.Sub(reqs[0].at); gap < 900*time.Millisecond {
		t.Fatalf("reconnect after clean EOF came after %v, want >= ~1s backoff", gap)
	}
	t.Logf("reconnect gap after clean EOF: %v", reqs[1].at.Sub(reqs[0].at))
	d.assertQuiet(t, "/events", 2, 2*time.Second)
	if n := len(cache.GetRecentEvents(hostID, 0)); n != len(actions) {
		t.Fatalf("cache holds %d events after reconnect, want %d (no phantom events)", n, len(actions))
	}
}

func TestEventStream_RequestShape(t *testing.T) {
	t.Parallel()
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.events = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			startJSONStream(w)
			blockUntilGone(r, done)
		}
	})
	startEventManager(t, d, "host-events-shape")

	req := d.waitForRequests(t, "/events", 1, 3*time.Second)[0]
	t.Logf("events request: %s %s?%s Accept=%q User-Agent=%q", req.method, req.path, req.raw,
		req.header.Get("Accept"), req.header.Get("User-Agent"))

	if req.method != http.MethodGet || req.path != "/v1.43/events" {
		t.Fatalf("events request = %s %s, want GET /v1.43/events", req.method, req.path)
	}
	for key := range req.query {
		if key != "filters" {
			t.Fatalf("unexpected events query parameter %q in %q", key, req.raw)
		}
	}
	var filters map[string]map[string]bool
	if err := json.Unmarshal([]byte(req.query.Get("filters")), &filters); err != nil {
		t.Fatalf("filters %q is not JSON: %v", req.query.Get("filters"), err)
	}
	if want := map[string]map[string]bool{"type": {"container": true}}; !reflect.DeepEqual(filters, want) {
		t.Fatalf("filters = %v, want %v", filters, want)
	}
	if pings := d.requests("/_ping"); len(pings) != 1 || pings[0].method != http.MethodHead || pings[0].path != "/_ping" {
		t.Fatalf("pings = %+v, want exactly one HEAD /_ping", pings)
	}
}

func TestEventStream_AbruptDisconnectForwardsCompleteEventsThenReconnects(t *testing.T) {
	t.Parallel()
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.events = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			enc, flush := startJSONStream(w)
			if call > 1 {
				blockUntilGone(r, done)
				return
			}
			_ = enc.Encode(containerEventWire("start", "db", 1700000000))
			_ = enc.Encode(containerEventWire("stop", "db", 1700000001))
			_, _ = w.Write([]byte(`{"Type":"conta`))
			flush()
			panic(http.ErrAbortHandler)
		}
	})
	hostID := "host-events-abrupt"
	_, cache := startEventManager(t, d, hostID)

	reqs := d.waitForRequests(t, "/events", 2, 3*time.Second)
	if gap := reqs[1].at.Sub(reqs[0].at); gap < 900*time.Millisecond {
		t.Fatalf("reconnect after disconnect came after %v, want >= ~1s backoff", gap)
	}
	d.assertQuiet(t, "/events", 2, 2*time.Second)
	got := cache.GetRecentEvents(hostID, 0)
	if len(got) != 2 || got[0].Action != "start" || got[1].Action != "stop" {
		t.Fatalf("forwarded events = %+v, want [start stop] and nothing from the truncated record", got)
	}
}

func TestEventStream_OpenFailureBacksOffExponentially(t *testing.T) {
	t.Parallel()
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.events = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			writeDockerError(w, http.StatusInternalServerError, "daemon unavailable")
		}
	})
	hostID := "host-events-500"
	_, cache := startEventManager(t, d, hostID)

	reqs := d.waitForRequests(t, "/events", 3, 6*time.Second)
	gaps := requestGaps(reqs[:3])
	t.Logf("open-failure reconnect gaps: %v", gaps)
	if gaps[0] < 900*time.Millisecond || gaps[1] < 1800*time.Millisecond {
		t.Fatalf("reconnect gaps = %v, want >= ~1s then >= ~2s", gaps)
	}
	if n := countWithin(reqs, reqs[0].at, 2500*time.Millisecond); n > 2 {
		t.Fatalf("%d /events requests within 2.5s of the first, want <= 2", n)
	}
	if n := len(cache.GetRecentEvents(hostID, 0)); n != 0 {
		t.Fatalf("cache holds %d events from failed opens, want 0", n)
	}
	if pings := d.requests("/_ping"); len(pings) != 1 {
		t.Fatalf("pings across reconnects = %d, want 1 (negotiated once per client)", len(pings))
	}
}

func TestEventStream_CancelDuringSetupStopsWithoutReconnect(t *testing.T) {
	t.Parallel()
	disconnected := make(chan time.Time, 1)
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.events = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			select {
			case <-r.Context().Done():
				disconnected <- time.Now()
			case <-done:
			}
		}
	})
	hostID := "host-events-cancel-setup"
	em, _ := startEventManager(t, d, hostID)

	d.waitForRequests(t, "/events", 1, 3*time.Second)
	cancelledAt := time.Now()
	em.RemoveHost(hostID)

	select {
	case at := <-disconnected:
		t.Logf("pending /events request aborted %v after cancel", at.Sub(cancelledAt))
	case <-time.After(time.Second):
		t.Fatal("cancel did not abort the /events request awaiting response headers")
	}
	d.assertQuiet(t, "/events", 1, 2*time.Second)
}

func TestEventStream_CancelDuringBackoffStopsWithoutReconnect(t *testing.T) {
	t.Parallel()
	d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
		d.events = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
			writeDockerError(w, http.StatusInternalServerError, "daemon unavailable")
		}
	})
	hostID := "host-events-cancel-backoff"
	em, _ := startEventManager(t, d, hostID)

	d.waitForRequests(t, "/events", 1, 3*time.Second)
	time.Sleep(200 * time.Millisecond)
	em.RemoveHost(hostID)
	d.assertQuiet(t, "/events", 1, 2500*time.Millisecond)
}
