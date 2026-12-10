// Package dockertest serves a fake Docker Engine API over HTTP so tests drive
// the real SDK client's request building and response decoding.
package dockertest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// Request is one call the daemon received, with the API version prefix split off.
type Request struct {
	Method     string
	Path       string
	APIVersion string
	Query      string
	Header     http.Header
	Body       []byte
}

// Daemon is a fake Docker daemon. Routes use net/http ServeMux patterns
// without the /vX.Y prefix, e.g. "GET /containers/{id}/json".
type Daemon struct {
	Server     *httptest.Server
	APIVersion string

	mux      *http.ServeMux
	mu       sync.Mutex
	requests []Request
}

var versionPrefix = regexp.MustCompile(`^/v(\d+\.\d+)(/.*)$`)

// New starts a daemon that answers /_ping with the given API-Version header.
func New(t *testing.T, apiVersion string) *Daemon {
	t.Helper()
	d := &Daemon{APIVersion: apiVersion, mux: http.NewServeMux()}
	d.mux.HandleFunc("/_ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", d.APIVersion)
		w.Header().Set("Ostype", "linux")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("OK"))
	})
	d.Server = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.Server.Close)
	return d
}

func (d *Daemon) serve(w http.ResponseWriter, r *http.Request) {
	rec := Request{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone()}
	if m := versionPrefix.FindStringSubmatch(r.URL.Path); m != nil {
		rec.APIVersion = m[1]
		rec.Path = m[2]
		r.URL.Path = m[2]
		r.URL.RawPath = ""
	}
	if r.Body != nil {
		rec.Body, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body = io.NopCloser(bytes.NewReader(rec.Body))
	}
	d.mu.Lock()
	d.requests = append(d.requests, rec)
	d.mu.Unlock()
	w.Header().Set("Api-Version", d.APIVersion)
	w.Header().Set("Ostype", "linux")
	d.mux.ServeHTTP(w, r)
}

// Host is the DOCKER_HOST value pointing at this daemon.
func (d *Daemon) Host() string {
	return "tcp://" + strings.TrimPrefix(d.Server.URL, "http://")
}

// Handle registers a route.
func (d *Daemon) Handle(pattern string, h http.HandlerFunc) {
	d.mux.HandleFunc(pattern, h)
}

// Requests returns every recorded call except pings.
func (d *Daemon) Requests() []Request {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Request, 0, len(d.requests))
	for _, r := range d.requests {
		if r.Path != "/_ping" {
			out = append(out, r)
		}
	}
	return out
}

// RequestsTo returns the recorded calls with the given method and path.
func (d *Daemon) RequestsTo(method, path string) []Request {
	var out []Request
	for _, r := range d.Requests() {
		if r.Method == method && r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// WriteJSON writes body with the daemon's JSON content type.
func WriteJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteError writes a daemon-style {"message": ...} error.
func WriteError(w http.ResponseWriter, status int, msg string) {
	b, _ := json.Marshal(map[string]string{"message": msg})
	WriteJSON(w, status, b)
}

// Fixture reads testdata/<engine>/<name> captured from a real daemon.
func Fixture(t *testing.T, engine, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(FixtureDir(), engine, name))
	if err != nil {
		t.Fatalf("read fixture %s/%s: %v", engine, name, err)
	}
	return b
}

// FixtureDir is the absolute testdata directory of this package.
func FixtureDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "testdata")
}
