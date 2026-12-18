package handlers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/darthnorse/dockmon-agent/internal/config"
	"github.com/darthnorse/dockmon-agent/internal/docker"
	"github.com/darthnorse/dockmon-agent/internal/dockertest"
	"github.com/sirupsen/logrus"
)

const statsContainerID = "f3ffd3b32febe75a4c01543b8f5ce3f99b1123d2b583e72d3b5d8ec1c96d180c"

type statsMode int

const (
	statsEOF statsMode = iota
	statsHoldOpen
	statsNotFound
)

// statsDaemon streams the captured Docker 29 stats records, flushing each one,
// then either ends the response (EOF) or holds it open until the client leaves.
type statsDaemon struct {
	*dockertest.Daemon
	frames       [][]byte
	disconnected chan struct{}
}

func newStatsDaemon(t *testing.T, mode statsMode) *statsDaemon {
	t.Helper()
	sd := &statsDaemon{
		Daemon:       dockertest.New(t, dockertest.Docker29.APIVersion),
		disconnected: make(chan struct{}, 16),
	}
	sc := bufio.NewScanner(bytes.NewReader(dockertest.Fixture(t, dockertest.Docker29.Dir, "stats_stream.jsonl")))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		sd.frames = append(sd.frames, append([]byte(nil), sc.Bytes()...))
	}
	if len(sd.frames) < 3 {
		t.Fatalf("need at least 3 captured stats frames, have %d", len(sd.frames))
	}
	sd.Handle("GET /containers/{id}/stats", func(w http.ResponseWriter, r *http.Request) {
		if mode == statsNotFound {
			dockertest.WriteError(w, http.StatusNotFound, "No such container: "+r.PathValue("id"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		for _, f := range sd.frames {
			_, _ = w.Write(append(f, '\n'))
			w.(http.Flusher).Flush()
		}
		if mode == statsHoldOpen {
			<-r.Context().Done()
			sd.disconnected <- struct{}{}
		}
	})
	return sd
}

func newTransportDockerClient(t *testing.T, d *dockertest.Daemon) *docker.Client {
	t.Helper()
	log := logrus.New()
	log.SetOutput(io.Discard)
	dc, err := docker.NewClient(&config.Config{DockerHost: d.Host()}, log)
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	t.Cleanup(func() { dc.Close() })
	return dc
}

// expectedCPUPercents recomputes `docker stats` CPU% from the raw captured
// frames without the SDK types.
func expectedCPUPercents(t *testing.T, frames [][]byte) []float64 {
	t.Helper()
	var out []float64
	for _, f := range frames {
		var s struct {
			CPU struct {
				Usage struct {
					Total float64 `json:"total_usage"`
				} `json:"cpu_usage"`
				System float64 `json:"system_cpu_usage"`
				Online float64 `json:"online_cpus"`
			} `json:"cpu_stats"`
			PreCPU struct {
				Usage struct {
					Total float64 `json:"total_usage"`
				} `json:"cpu_usage"`
				System float64 `json:"system_cpu_usage"`
			} `json:"precpu_stats"`
		}
		if err := json.Unmarshal(f, &s); err != nil {
			t.Fatal(err)
		}
		cpu := s.CPU.Usage.Total - s.PreCPU.Usage.Total
		sys := s.CPU.System - s.PreCPU.System
		pct := 0.0
		if cpu > 0 && sys > 0 {
			pct = cpu / sys * s.CPU.Online * 100
		}
		out = append(out, math.Round(pct*10)/10)
	}
	return out
}

func newTransportHandler(t *testing.T, sd *statsDaemon) (*StatsHandler, *messageRecorder, *waitRecorder) {
	t.Helper()
	log := logrus.New()
	log.SetOutput(io.Discard)
	msgs := &messageRecorder{}
	waits := &waitRecorder{}
	h := newStatsHandler(newTransportDockerClient(t, sd.Daemon), log, msgs.send)
	h.wait = waits.wait
	return h, msgs, waits
}

func TestStatsTransport_RequestQuery(t *testing.T) {
	sd := newStatsDaemon(t, statsEOF)
	stream, err := newTransportDockerClient(t, sd.Daemon).ContainerStats(context.Background(), statsContainerID, true)
	if err != nil {
		t.Fatalf("ContainerStats: %v", err)
	}
	_, _ = io.Copy(io.Discard, stream.Body)
	stream.Body.Close()

	reqs := sd.RequestsTo(http.MethodGet, "/containers/"+statsContainerID+"/stats")
	if len(reqs) != 1 {
		t.Fatalf("stats requests: %d (all: %+v)", len(reqs), sd.Requests())
	}
	if reqs[0].Query != "stream=true" {
		t.Errorf("query = %q, want %q", reqs[0].Query, "stream=true")
	}
	t.Logf("negotiated API version against a %s daemon: %s", dockertest.Docker29.APIVersion, reqs[0].APIVersion)
}

func TestStatsTransport_MultipleSamplesWithCPUDeltas(t *testing.T) {
	sd := newStatsDaemon(t, statsHoldOpen)
	h, msgs, _ := newTransportHandler(t, sd)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := h.StartContainerStats(ctx, statsContainerID, "agentpre-fixture-ports"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "all captured samples", func() bool { return msgs.count() >= len(sd.frames) })

	want := expectedCPUPercents(t, sd.frames)
	msgs.mu.Lock()
	sent := append([]sentMessage(nil), msgs.sent...)
	msgs.mu.Unlock()
	if len(sent) != len(sd.frames) {
		t.Fatalf("sent %d messages for %d frames", len(sent), len(sd.frames))
	}
	for i, m := range sent {
		if m.msgType != "container_stats" || m.payload["container_id"] != statsContainerID {
			t.Errorf("msg %d: type=%q id=%v", i, m.msgType, m.payload["container_id"])
		}
		if got := m.payload["cpu_percent"].(float64); got != want[i] {
			t.Errorf("msg %d cpu_percent = %v, want %v", i, got, want[i])
		}
		if m.payload["memory_usage"].(uint64) == 0 || m.payload["memory_limit"].(uint64) == 0 {
			t.Errorf("msg %d memory: %v / %v", i, m.payload["memory_usage"], m.payload["memory_limit"])
		}
	}
	if want[0] != 0 {
		t.Errorf("first sample has no precpu baseline; want 0, computed %v", want[0])
	}
	for i := 1; i < len(want); i++ {
		if want[i] <= 0 {
			t.Errorf("sample %d: CPU delta should be positive, got %v", i, want[i])
		}
	}

	h.StopContainerStats(statsContainerID)
	select {
	case <-sd.disconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("stopping the collector did not close the daemon stream")
	}
}

func TestStatsTransport_CancelUnblocksBlockedRead(t *testing.T) {
	sd := newStatsDaemon(t, statsHoldOpen)
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := newTransportDockerClient(t, sd.Daemon).ContainerStats(ctx, statsContainerID, true)
	if err != nil {
		t.Fatalf("ContainerStats: %v", err)
	}
	defer stream.Body.Close()

	dec := json.NewDecoder(stream.Body)
	for i := range sd.frames {
		var v map[string]any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}

	done := make(chan error, 1)
	go func() {
		var v map[string]any
		done <- dec.Decode(&v)
	}()
	select {
	case err := <-done:
		t.Fatalf("read returned before cancel: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("blocked read returned nil after cancel")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not unblock the read")
	}
	select {
	case <-sd.disconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not see the client leave")
	}
}

func TestStatsTransport_EOFReopensAfterBackoff(t *testing.T) {
	sd := newStatsDaemon(t, statsEOF)
	h, msgs, waits := newTransportHandler(t, sd)
	waits.stopAt = 2

	if err := h.StartContainerStats(context.Background(), statsContainerID, "agentpre-fixture-ports"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "collector to exit", func() bool {
		h.streamsMu.RLock()
		defer h.streamsMu.RUnlock()
		return len(h.streams) == 0
	})

	if got := len(sd.RequestsTo(http.MethodGet, "/containers/"+statsContainerID+"/stats")); got != 2 {
		t.Errorf("stats requests = %d, want 2 (open, EOF, reopen, EOF)", got)
	}
	if got := waits.recorded(); len(got) != 2 || got[0] != time.Second || got[1] != 2*time.Second {
		t.Errorf("backoff waits = %v, want [1s 2s]", got)
	}
	if got := msgs.count(); got != 2*len(sd.frames) {
		t.Errorf("messages = %d, want %d", got, 2*len(sd.frames))
	}
}

func TestStatsTransport_NotFoundIsTerminal(t *testing.T) {
	sd := newStatsDaemon(t, statsNotFound)
	h, msgs, waits := newTransportHandler(t, sd)

	if err := h.StartContainerStats(context.Background(), statsContainerID, "gone"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "collector to exit", func() bool {
		h.streamsMu.RLock()
		defer h.streamsMu.RUnlock()
		return len(h.streams) == 0
	})

	if got := len(sd.RequestsTo(http.MethodGet, "/containers/"+statsContainerID+"/stats")); got != 1 {
		t.Errorf("stats requests = %d, want 1", got)
	}
	if got := waits.recorded(); len(got) != 0 {
		t.Errorf("a 404 must not retry; waits = %v", got)
	}
	if msgs.count() != 0 {
		t.Errorf("messages sent for a missing container: %d", msgs.count())
	}
}
