package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/darthnorse/dockmon-agent/internal/config"
	"github.com/darthnorse/dockmon-agent/internal/docker"
	"github.com/darthnorse/dockmon-agent/internal/dockertest"
	"github.com/gorilla/websocket"
	"github.com/sirupsen/logrus"
)

// backendSink is the backend end of the agent's WebSocket: every frame the
// agent writes arrives on frames.
type backendSink struct {
	frames chan []byte
}

func newBackendSink(t *testing.T) (*backendSink, *websocket.Conn) {
	t.Helper()
	sink := &backendSink{frames: make(chan []byte, 256)}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			sink.frames <- data
		}
	}))
	t.Cleanup(srv.Close)

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial backend sink: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return sink, conn
}

func (s *backendSink) next(t *testing.T) []byte {
	t.Helper()
	select {
	case f := <-s.frames:
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a frame from the agent")
		return nil
	}
}

func quietLogger() *logrus.Logger {
	log := logrus.New()
	log.SetOutput(io.Discard)
	return log
}

func newDockerClient(t *testing.T, d *dockertest.Daemon) *docker.Client {
	t.Helper()
	dc, err := docker.NewClient(&config.Config{DockerHost: d.Host()}, quietLogger())
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	t.Cleanup(func() { dc.Close() })
	return dc
}
