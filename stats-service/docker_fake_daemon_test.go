package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type sdkRequest struct {
	at     time.Time
	method string
	path   string
	query  url.Values
	raw    string
	header http.Header
}

type fakeHandler func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{})

type fakeDockerDaemon struct {
	srv            *httptest.Server
	done           chan struct{}
	pingAPIVersion string
	pingStatus     int
	events         fakeHandler
	stats          fakeHandler

	mu         sync.Mutex
	reqs       []sdkRequest
	eventCalls int
	statsCalls int
}

func newFakeDockerDaemon(t *testing.T, configure func(d *fakeDockerDaemon)) *fakeDockerDaemon {
	t.Helper()
	d := &fakeDockerDaemon{
		done:           make(chan struct{}),
		pingAPIVersion: "1.43",
		pingStatus:     http.StatusOK,
	}
	if configure != nil {
		configure(d)
	}
	d.srv = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(func() {
		close(d.done)
		d.srv.Close()
	})
	return d
}

func (d *fakeDockerDaemon) addr() string {
	return "tcp://" + d.srv.Listener.Addr().String()
}

func (d *fakeDockerDaemon) serve(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.reqs = append(d.reqs, sdkRequest{
		at:     time.Now(),
		method: r.Method,
		path:   r.URL.Path,
		query:  r.URL.Query(),
		raw:    r.URL.RawQuery,
		header: r.Header.Clone(),
	})
	d.mu.Unlock()

	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
		if d.pingAPIVersion != "" {
			w.Header().Set("Api-Version", d.pingAPIVersion)
		}
		w.Header().Set("Ostype", "linux")
		w.WriteHeader(d.pingStatus)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("OK"))
		}
	case strings.HasSuffix(r.URL.Path, "/events") && d.events != nil:
		d.mu.Lock()
		d.eventCalls++
		call := d.eventCalls
		d.mu.Unlock()
		d.events(w, r, call, d.done)
	case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/stats") && d.stats != nil:
		d.mu.Lock()
		d.statsCalls++
		call := d.statsCalls
		d.mu.Unlock()
		d.stats(w, r, call, d.done)
	default:
		writeDockerError(w, http.StatusNotFound, "page not found")
	}
}

func (d *fakeDockerDaemon) requests(pathSuffix string) []sdkRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []sdkRequest
	for _, r := range d.reqs {
		if strings.HasSuffix(r.path, pathSuffix) {
			out = append(out, r)
		}
	}
	return out
}

func (d *fakeDockerDaemon) waitForRequests(t *testing.T, pathSuffix string, n int, timeout time.Duration) []sdkRequest {
	t.Helper()
	awaitCondition(t, timeout, func() bool { return len(d.requests(pathSuffix)) >= n },
		"waiting for requests to "+pathSuffix)
	return d.requests(pathSuffix)
}

func (d *fakeDockerDaemon) assertQuiet(t *testing.T, pathSuffix string, want int, period time.Duration) {
	t.Helper()
	time.Sleep(period)
	if got := len(d.requests(pathSuffix)); got != want {
		t.Fatalf("requests to %s after %v quiet period = %d, want %d", pathSuffix, period, got, want)
	}
}

func awaitCondition(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v: %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func requestGaps(reqs []sdkRequest) []time.Duration {
	var gaps []time.Duration
	for i := 1; i < len(reqs); i++ {
		gaps = append(gaps, reqs[i].at.Sub(reqs[i-1].at))
	}
	return gaps
}

func countWithin(reqs []sdkRequest, from time.Time, window time.Duration) int {
	n := 0
	for _, r := range reqs {
		if !r.at.Before(from) && r.at.Before(from.Add(window)) {
			n++
		}
	}
	return n
}

func writeDockerError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

func startJSONStream(w http.ResponseWriter) (*json.Encoder, func()) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	flusher := w.(http.Flusher)
	flusher.Flush()
	return json.NewEncoder(w), flusher.Flush
}

func blockUntilGone(r *http.Request, done <-chan struct{}) {
	select {
	case <-r.Context().Done():
	case <-done:
	}
}
