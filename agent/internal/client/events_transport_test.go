package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/darthnorse/dockmon-agent/internal/dockertest"
	"github.com/darthnorse/dockmon-agent/internal/handlers"
)

type capturedEvent struct {
	ID          string `json:"id"`
	Type        string `json:"Type"`
	Action      string `json:"Action"`
	Time        int64  `json:"time"`
	TimeNano    int64  `json:"timeNano"`
	ActorID     string
	ActorName   string
	ActorImage  string
	ActorSignal string
}

func loadEvents(t *testing.T, e dockertest.Engine, name string) ([][]byte, []capturedEvent) {
	t.Helper()
	var lines [][]byte
	var parsed []capturedEvent
	for _, l := range bytes.Split(bytes.TrimSpace(dockertest.Fixture(t, e.Dir, name)), []byte("\n")) {
		var raw struct {
			capturedEvent
			Actor struct {
				ID         string
				Attributes map[string]string
			}
		}
		if err := json.Unmarshal(l, &raw); err != nil {
			t.Fatalf("event fixture: %v", err)
		}
		ev := raw.capturedEvent
		ev.ActorID = raw.Actor.ID
		ev.ActorName = raw.Actor.Attributes["name"]
		ev.ActorImage = raw.Actor.Attributes["image"]
		ev.ActorSignal = raw.Actor.Attributes["signal"]
		lines = append(lines, l)
		parsed = append(parsed, ev)
	}
	return lines, parsed
}

type eventsHarness struct {
	c        *WebSocketClient
	sink     *backendSink
	daemon   *dockertest.Daemon
	finished chan struct{}
}

func newEventsHarness(t *testing.T, e dockertest.Engine, events http.HandlerFunc) *eventsHarness {
	t.Helper()
	d := dockertest.New(t, e.APIVersion)
	d.Handle("GET /events", events)
	d.Handle("GET /containers/{id}/stats", func(w http.ResponseWriter, r *http.Request) {
		dockertest.WriteError(w, http.StatusNotFound, "No such container: "+r.PathValue("id"))
	})
	sink, conn := newBackendSink(t)
	dc := newDockerClient(t, d)
	log := quietLogger()
	c := &WebSocketClient{docker: dc, log: log, conn: conn, stopChan: make(chan struct{})}
	c.statsHandler = handlers.NewStatsHandler(dc, log, c.sendEvent)
	t.Cleanup(c.statsHandler.StopAll)
	return &eventsHarness{c: c, sink: sink, daemon: d, finished: make(chan struct{})}
}

func (h *eventsHarness) run(ctx context.Context) {
	go func() {
		defer close(h.finished)
		h.c.streamEvents(ctx)
	}()
}

func (h *eventsHarness) waitReturn(t *testing.T, why string) {
	t.Helper()
	select {
	case <-h.finished:
	case <-time.After(3 * time.Second):
		t.Fatalf("streamEvents did not return after %s", why)
	}
}

type forwardedEvent struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Payload struct {
		ContainerID   string            `json:"container_id"`
		ContainerName string            `json:"container_name"`
		Image         string            `json:"image"`
		Action        string            `json:"action"`
		Timestamp     time.Time         `json:"timestamp"`
		Attributes    map[string]string `json:"attributes"`
	} `json:"payload"`
}

func (s *backendSink) drain(t *testing.T, n int) []forwardedEvent {
	t.Helper()
	out := make([]forwardedEvent, 0, n)
	for i := 0; i < n; i++ {
		var ev forwardedEvent
		decode(t, s.next(t), &ev)
		out = append(out, ev)
	}
	select {
	case extra := <-s.frames:
		t.Fatalf("unexpected extra frame: %s", extra)
	case <-time.After(150 * time.Millisecond):
	}
	return out
}

// eventsCalls serves call n (1-based) of GET /events with handlers[n-1], and every later call with
// the last handler, recording when each call arrived.
type eventsCalls struct {
	mu       sync.Mutex
	at       []time.Time
	handlers []http.HandlerFunc
}

func (e *eventsCalls) serve(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.at = append(e.at, time.Now())
	h := e.handlers[min(len(e.at), len(e.handlers))-1]
	e.mu.Unlock()
	h(w, r)
}

func (e *eventsCalls) wait(t *testing.T, n int, timeout time.Duration) []time.Time {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		e.mu.Lock()
		got := slices.Clone(e.at)
		e.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d /events calls within %v, want %d", len(got), timeout, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *eventsCalls) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.at)
}

func streamLines(lines ...[]byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		for _, l := range lines {
			_, _ = w.Write(append(l, '\n'))
		}
		w.(http.Flusher).Flush()
	}
}

func streamLinesThenIdle(lines ...[]byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		streamLines(lines...)(w, r)
		<-r.Context().Done()
	}
}

func eventsUnavailable(w http.ResponseWriter, r *http.Request) {
	dockertest.WriteError(w, http.StatusInternalServerError, "events unavailable")
}

func (h *eventsHarness) runCancellable(t *testing.T) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.run(ctx)
	return cancel
}

func TestEventsConsumer_ForwardsContainerEvents(t *testing.T) {
	for _, e := range dockertest.Engines {
		t.Run(e.Dir, func(t *testing.T) {
			containerLines, want := loadEvents(t, e, "events_stream.jsonl")
			networkLines, _ := loadEvents(t, e, "events_network.jsonl")
			body := append([][]byte{networkLines[0]}, containerLines...)

			h := newEventsHarness(t, e, streamLinesThenIdle(body...))
			cancel := h.runCancellable(t)

			got := h.sink.drain(t, len(want))
			for i, ev := range got {
				w := want[i]
				if ev.Type != "event" || ev.Command != "container_event" {
					t.Errorf("event %d envelope: %s/%s", i, ev.Type, ev.Command)
				}
				p := ev.Payload
				if p.ContainerID != w.ActorID || p.ContainerName != w.ActorName || p.Image != w.ActorImage || p.Action != w.Action {
					t.Errorf("event %d: %+v, want actor %s name %s image %s action %s", i, p, w.ActorID, w.ActorName, w.ActorImage, w.Action)
				}
				if !p.Timestamp.Equal(time.Unix(w.Time, 0)) {
					t.Errorf("event %d timestamp %v, want whole seconds %v", i, p.Timestamp, time.Unix(w.Time, 0))
				}
				if p.Attributes["signal"] != w.ActorSignal {
					t.Errorf("event %d attributes %v", i, p.Attributes)
				}
			}

			reqs := h.daemon.RequestsTo(http.MethodGet, "/events")
			if len(reqs) != 1 {
				t.Errorf("events requests = %d, want 1 while the stream stays open", len(reqs))
			}
			if reqs[0].Query != "" {
				t.Errorf("events query = %q, want none", reqs[0].Query)
			}

			var startNano int64
			for _, w := range want {
				if w.Action == "start" || w.Action == "restart" {
					startNano = w.TimeNano
				}
			}
			wantStarted := time.Unix(0, startNano).UTC().Format(time.RFC3339Nano)
			if got, ok := h.c.docker.LookupStartedAt(want[0].ActorID); !ok || got != wantStarted {
				t.Errorf("startedAt cache = %q (%v), want %q from timeNano", got, ok, wantStarted)
			}

			cancel()
			h.waitReturn(t, "context cancel")
		})
	}
}

func TestEventsConsumer_ReopensAfterEOF(t *testing.T) {
	lines, want := loadEvents(t, dockertest.Docker29, "events_stream.jsonl")
	calls := &eventsCalls{handlers: []http.HandlerFunc{streamLines(lines[0]), streamLinesThenIdle(lines[1])}}
	h := newEventsHarness(t, dockertest.Docker29, calls.serve)
	cancel := h.runCancellable(t)

	got := h.sink.drain(t, 2)
	for i, ev := range got {
		if ev.Payload.Action != want[i].Action {
			t.Errorf("event %d action %q, want %q", i, ev.Payload.Action, want[i].Action)
		}
	}
	at := calls.wait(t, 2, 3*time.Second)
	if gap := at[1].Sub(at[0]); gap < 900*time.Millisecond {
		t.Errorf("reopened after %v, want >= ~1s backoff", gap)
	}
	if reqs := h.daemon.RequestsTo(http.MethodGet, "/events"); reqs[1].Query != "" {
		t.Errorf("reopened events query = %q, want none", reqs[1].Query)
	}

	cancel()
	h.waitReturn(t, "context cancel")
}

func TestEventsConsumer_ReopensAfterDaemonDisconnectMidStream(t *testing.T) {
	lines, want := loadEvents(t, dockertest.Docker29, "events_stream.jsonl")
	drop := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		for _, l := range lines[:2] {
			_, _ = w.Write(append(l, '\n'))
		}
		_, _ = w.Write(lines[2][:len(lines[2])/2])
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}
	calls := &eventsCalls{handlers: []http.HandlerFunc{drop, streamLinesThenIdle(lines[2])}}
	h := newEventsHarness(t, dockertest.Docker29, calls.serve)
	cancel := h.runCancellable(t)

	got := h.sink.drain(t, 3)
	for i, ev := range got {
		if ev.Payload.Action != want[i].Action {
			t.Errorf("event %d action %q, want %q", i, ev.Payload.Action, want[i].Action)
		}
	}
	if n := calls.count(); n != 2 {
		t.Errorf("events requests = %d, want 2", n)
	}

	cancel()
	h.waitReturn(t, "context cancel")
}

func TestEventsConsumer_OpenFailureRetriesWithExponentialBackoff(t *testing.T) {
	calls := &eventsCalls{handlers: []http.HandlerFunc{eventsUnavailable}}
	h := newEventsHarness(t, dockertest.Docker29, calls.serve)
	cancel := h.runCancellable(t)

	at := calls.wait(t, 3, 5*time.Second)
	if g1, g2 := at[1].Sub(at[0]), at[2].Sub(at[1]); g1 < 900*time.Millisecond || g2 < 1800*time.Millisecond {
		t.Errorf("retry gaps = %v, %v, want >= ~1s then >= ~2s", g1, g2)
	}
	h.sink.drain(t, 0)

	cancel()
	h.waitReturn(t, "cancel during backoff")
}

func TestEventsConsumer_StopDuringBackoffDoesNotReopen(t *testing.T) {
	calls := &eventsCalls{handlers: []http.HandlerFunc{eventsUnavailable}}
	h := newEventsHarness(t, dockertest.Docker29, calls.serve)
	h.runCancellable(t)

	calls.wait(t, 1, 3*time.Second)
	time.Sleep(100 * time.Millisecond)
	close(h.c.stopChan)
	select {
	case <-h.finished:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("streamEvents did not return promptly on stop during backoff")
	}
	time.Sleep(1500 * time.Millisecond)
	if n := calls.count(); n != 1 {
		t.Errorf("events requests = %d after stop, want 1", n)
	}
}

func TestEventsConsumer_ReopenRestartsStatsForRunningContainers(t *testing.T) {
	e := dockertest.Docker29
	calls := &eventsCalls{handlers: []http.HandlerFunc{streamLines(), streamLinesThenIdle()}}
	h := newEventsHarness(t, e, calls.serve)
	h.daemon.Handle("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		dockertest.WriteJSON(w, http.StatusOK, dockertest.Fixture(t, e.Dir, "containers_list.json"))
	})
	h.runCancellable(t)

	at := calls.wait(t, 2, 3*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for {
		var statsAfterReopen int
		for _, r := range h.daemon.Requests() {
			if r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/stats") {
				statsAfterReopen++
			}
		}
		if statsAfterReopen >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stats requests after the reopen at %v = %d, want one per running container (2)", at[1], statsAfterReopen)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(h.daemon.RequestsTo(http.MethodGet, "/containers/json")); n != 1 {
		t.Errorf("container list requests = %d, want 1 (on the reopen only)", n)
	}
}

func TestEventsConsumer_CancelAndStopWhileIdle(t *testing.T) {
	idle := streamLinesThenIdle()

	t.Run("context cancel", func(t *testing.T) {
		h := newEventsHarness(t, dockertest.Docker29, idle)
		cancel := h.runCancellable(t)
		time.Sleep(50 * time.Millisecond)
		cancel()
		h.waitReturn(t, "context cancel")
	})
	t.Run("stop signal", func(t *testing.T) {
		h := newEventsHarness(t, dockertest.Docker29, idle)
		h.runCancellable(t)
		time.Sleep(50 * time.Millisecond)
		close(h.c.stopChan)
		h.waitReturn(t, "stop signal")
	})
}
