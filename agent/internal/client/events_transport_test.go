package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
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

func TestEventsConsumer_ForwardsContainerEventsThenReturnsOnEOF(t *testing.T) {
	for _, e := range dockertest.Engines {
		t.Run(e.Dir, func(t *testing.T) {
			containerLines, want := loadEvents(t, e, "events_stream.jsonl")
			networkLines, _ := loadEvents(t, e, "events_network.jsonl")
			body := append([][]byte{networkLines[0]}, containerLines...)

			h := newEventsHarness(t, e, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				for _, l := range body {
					_, _ = w.Write(append(l, '\n'))
					w.(http.Flusher).Flush()
				}
			})
			h.run(context.Background())

			got := h.sink.drain(t, len(want))
			h.waitReturn(t, "EOF")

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
				t.Errorf("events requests = %d; today the consumer does not reopen the stream", len(reqs))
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
		})
	}
}

func TestEventsConsumer_DaemonDisconnectMidStream(t *testing.T) {
	lines, want := loadEvents(t, dockertest.Docker29, "events_stream.jsonl")
	h := newEventsHarness(t, dockertest.Docker29, func(w http.ResponseWriter, r *http.Request) {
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
	})
	h.run(context.Background())

	got := h.sink.drain(t, 2)
	h.waitReturn(t, "the daemon dropped the connection")
	for i, ev := range got {
		if ev.Payload.Action != want[i].Action {
			t.Errorf("event %d action %q, want %q", i, ev.Payload.Action, want[i].Action)
		}
	}
	if n := len(h.daemon.RequestsTo(http.MethodGet, "/events")); n != 1 {
		t.Errorf("events requests = %d; today there is no reconnect", n)
	}
}

func TestEventsConsumer_ErrorStatusOnOpen(t *testing.T) {
	h := newEventsHarness(t, dockertest.Docker29, func(w http.ResponseWriter, r *http.Request) {
		dockertest.WriteError(w, http.StatusInternalServerError, "events unavailable")
	})
	h.run(context.Background())
	h.waitReturn(t, "a 500 on open")
	h.sink.drain(t, 0)
	if n := len(h.daemon.RequestsTo(http.MethodGet, "/events")); n != 1 {
		t.Errorf("events requests = %d; today there is no retry", n)
	}
}

func TestEventsConsumer_CancelAndStopWhileIdle(t *testing.T) {
	idle := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}

	t.Run("context cancel", func(t *testing.T) {
		h := newEventsHarness(t, dockertest.Docker29, idle)
		ctx, cancel := context.WithCancel(context.Background())
		h.run(ctx)
		time.Sleep(50 * time.Millisecond)
		cancel()
		h.waitReturn(t, "context cancel")
	})
	t.Run("stop signal", func(t *testing.T) {
		h := newEventsHarness(t, dockertest.Docker29, idle)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.run(ctx)
		time.Sleep(50 * time.Millisecond)
		close(h.c.stopChan)
		h.waitReturn(t, "stop signal")
	})
}
