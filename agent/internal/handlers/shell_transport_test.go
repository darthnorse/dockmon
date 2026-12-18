package handlers

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/darthnorse/dockmon-agent/internal/dockertest"
	"github.com/darthnorse/dockmon-agent/pkg/types"
	"github.com/sirupsen/logrus"
)

const (
	shellContainerID = "f3ffd3b32feb"
	shellExecID      = "ecdb0dc075132f6e52d7184ae30646d83845c28b8dce3bca31bdd56f61d88fbe"
	shellBanner      = "/ # "
)

// The response a Docker 29.1.5 daemon actually sends for a TTY exec start.
const upgradedHead = "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nApi-Version: 1.52\r\n\r\n"

// execDaemon implements exec create/start/resize. Start hijacks the
// connection and answers 101 only once release is closed (immediately when
// nil), with the first output in the same write as the headers.
type execDaemon struct {
	*dockertest.Daemon
	release   chan struct{}
	startSeen chan struct{}
	stdin     chan []byte
	closed    chan struct{}
	hangups   chan execCreate

	mu          sync.Mutex
	conn        net.Conn
	creates     map[string]execCreate
	hangupDelay time.Duration
}

type execCreate struct {
	Cmd          []string
	Env          []string
	AttachStdin  bool
	AttachStdout bool
	Tty          bool
}

func newExecDaemon(t *testing.T, release chan struct{}) *execDaemon {
	t.Helper()
	ed := &execDaemon{
		Daemon:    dockertest.New(t, dockertest.Docker29.APIVersion),
		release:   release,
		startSeen: make(chan struct{}),
		stdin:     make(chan []byte, 64),
		closed:    make(chan struct{}),
		hangups:   make(chan execCreate, 16),
		creates:   map[string]execCreate{},
	}
	ed.Handle("POST /containers/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		var cfg execCreate
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			t.Errorf("exec create body: %v", err)
		}
		ed.mu.Lock()
		id := shellExecID
		if len(ed.creates) > 0 {
			id = "hangup-" + strconv.Itoa(len(ed.creates))
		}
		ed.creates[id] = cfg
		delay := ed.hangupDelay
		ed.mu.Unlock()
		if id != shellExecID {
			time.Sleep(delay)
		}
		dockertest.WriteJSON(w, http.StatusCreated, []byte(`{"Id":"`+id+`"}`))
	})
	ed.Handle("POST /exec/{id}/resize", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	ed.Handle("POST /exec/{id}/start", func(w http.ResponseWriter, r *http.Request) {
		var start struct{ Detach bool }
		_ = json.NewDecoder(r.Body).Decode(&start)
		if start.Detach {
			ed.mu.Lock()
			cfg := ed.creates[r.PathValue("id")]
			ed.mu.Unlock()
			ed.hangups <- cfg
			w.WriteHeader(http.StatusOK)
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		ed.mu.Lock()
		ed.conn = conn
		ed.mu.Unlock()
		close(ed.startSeen)
		if ed.release != nil {
			<-ed.release
		}
		_, _ = conn.Write([]byte(upgradedHead + shellBanner))
		go ed.pump(conn, buf.Reader)
	})
	t.Cleanup(func() {
		ed.mu.Lock()
		if ed.conn != nil {
			ed.conn.Close()
		}
		ed.mu.Unlock()
	})
	return ed
}

// pump records stdin and echoes it, as a TTY would, until the client hangs up.
func (ed *execDaemon) pump(conn net.Conn, r *bufio.Reader) {
	defer close(ed.closed)
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			in := append([]byte(nil), buf[:n]...)
			ed.stdin <- in
			_, _ = conn.Write(in)
		}
		if err != nil {
			return
		}
	}
}

// expectHangup asserts that the session's shell processes were sent a hang-up exec.
func (ed *execDaemon) expectHangup(t *testing.T, sessionID string) {
	t.Helper()
	select {
	case cfg := <-ed.hangups:
		if len(cfg.Env) != 1 || cfg.Env[0] != "DOCKMON_KILL_SESSION="+sessionID {
			t.Errorf("hang-up exec Env = %v, want only DOCKMON_KILL_SESSION=%s", cfg.Env, sessionID)
		}
		if len(cfg.Cmd) != 3 || cfg.Cmd[0] != "/bin/sh" || cfg.Cmd[1] != "-c" || strings.Contains(cfg.Cmd[2], sessionID) {
			t.Errorf("hang-up exec Cmd = %q, want /bin/sh -c <script> with the session id passed only in Env", cfg.Cmd)
		}
		if cfg.Tty || cfg.AttachStdin || cfg.AttachStdout {
			t.Errorf("hang-up exec must be detached: %+v", cfg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no hang-up exec for session %s", sessionID)
	}
}

// hangUp ends the shell from the daemon side, as when the user types exit.
func (ed *execDaemon) hangUp() {
	ed.mu.Lock()
	defer ed.mu.Unlock()
	ed.conn.Close()
}

type shellEvents struct {
	ch chan types.ShellDataEvent
}

func (s *shellEvents) send(eventType string, payload interface{}) error {
	if eventType != "shell_data" {
		return nil
	}
	s.ch <- payload.(types.ShellDataEvent)
	return nil
}

func (s *shellEvents) next(t *testing.T) types.ShellDataEvent {
	t.Helper()
	select {
	case ev := <-s.ch:
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for a shell_data event")
		return types.ShellDataEvent{}
	}
}

func (s *shellEvents) nextData(t *testing.T) string {
	t.Helper()
	ev := s.next(t)
	if ev.Action != "data" {
		t.Fatalf("event %+v, want data", ev)
	}
	b, err := base64.StdEncoding.DecodeString(ev.Data)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newShellUnderTest(t *testing.T, ed *execDaemon) (*ShellHandler, *shellEvents) {
	t.Helper()
	log := logrus.New()
	log.SetOutput(io.Discard)
	events := &shellEvents{ch: make(chan types.ShellDataEvent, 64)}
	return NewShellHandler(newTransportDockerClient(t, ed.Daemon), log, events.send), events
}

func TestShellTransport_Session(t *testing.T) {
	ed := newExecDaemon(t, nil)
	h, events := newShellUnderTest(t, ed)
	ctx := context.Background()

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "start", ContainerID: shellContainerID, SessionID: "s1"})
	if ev := events.next(t); ev.Action != "started" || ev.SessionID != "s1" {
		t.Fatalf("first event %+v, want started", ev)
	}
	if got := events.nextData(t); got != shellBanner {
		t.Fatalf("first output %q, want the bytes that arrived with the 101", got)
	}

	create := ed.RequestsTo(http.MethodPost, "/containers/"+shellContainerID+"/exec")
	if len(create) != 1 {
		t.Fatalf("exec create calls: %d", len(create))
	}
	var cfg map[string]any
	if err := json.Unmarshal(create[0].Body, &cfg); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": true} {
		if cfg[k] != v {
			t.Errorf("exec create %s = %v, want %v", k, cfg[k], v)
		}
	}
	if env, _ := cfg["Env"].([]any); len(env) != 2 || env[0] != "TERM=xterm-256color" || env[1] != "DOCKMON_SHELL_SESSION=s1" {
		t.Errorf("exec create Env = %v", cfg["Env"])
	}

	start := ed.RequestsTo(http.MethodPost, "/exec/"+shellExecID+"/start")
	if len(start) != 1 {
		t.Fatalf("exec start calls: %d", len(start))
	}
	if start[0].Header.Get("Upgrade") != "tcp" || start[0].Header.Get("Connection") != "Upgrade" {
		t.Errorf("exec start upgrade headers: %v", start[0].Header)
	}
	var startBody map[string]any
	if err := json.Unmarshal(start[0].Body, &startBody); err != nil {
		t.Fatal(err)
	}
	if startBody["Tty"] != true || startBody["Detach"] != false {
		t.Errorf("exec start body %s", start[0].Body)
	}

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "data", SessionID: "s1", Data: base64.StdEncoding.EncodeToString([]byte("ls -la\n"))})
	select {
	case in := <-ed.stdin:
		if string(in) != "ls -la\n" {
			t.Errorf("daemon stdin %q", in)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stdin never reached the daemon")
	}
	if got := events.nextData(t); got != "ls -la\n" {
		t.Errorf("echo %q", got)
	}

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "resize", SessionID: "s1", Cols: 120, Rows: 40})
	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "resize", SessionID: "s1", Cols: 0, Rows: 40})
	resizes := ed.RequestsTo(http.MethodPost, "/exec/"+shellExecID+"/resize")
	if len(resizes) != 1 {
		t.Fatalf("resize calls = %d, want 1 (zero dimensions are dropped)", len(resizes))
	}
	if resizes[0].Query != "h=40&w=120" {
		t.Errorf("resize query %q, want h=40&w=120", resizes[0].Query)
	}

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "close", SessionID: "s1"})
	select {
	case <-ed.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("closing the session did not close the hijacked connection")
	}
	if ev := events.next(t); ev.Action != "closed" {
		t.Errorf("after close: %+v, want closed", ev)
	}
	ed.expectHangup(t, "s1")
}

func TestShellTransport_DaemonEndsShell(t *testing.T) {
	ed := newExecDaemon(t, nil)
	h, events := newShellUnderTest(t, ed)

	h.HandleCommand(context.Background(), types.ShellSessionCommand{Action: "start", ContainerID: shellContainerID, SessionID: "s2"})
	if ev := events.next(t); ev.Action != "started" {
		t.Fatalf("%+v", ev)
	}
	events.nextData(t)

	ed.hangUp()
	if ev := events.next(t); ev.Action != "closed" {
		t.Fatalf("after daemon hang-up: %+v, want closed", ev)
	}
	waitFor(t, "session removal", func() bool {
		h.sessionsMu.RLock()
		defer h.sessionsMu.RUnlock()
		return len(h.sessions) == 0
	})
	ed.expectHangup(t, "s2")
}

func TestShellTransport_CloseAllWaitsForASessionAlreadyClosing(t *testing.T) {
	ed := newExecDaemon(t, nil)
	ed.hangupDelay = 200 * time.Millisecond
	h, events := newShellUnderTest(t, ed)
	ctx := context.Background()

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "start", ContainerID: shellContainerID, SessionID: "s5"})
	if ev := events.next(t); ev.Action != "started" {
		t.Fatalf("%+v", ev)
	}

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "close", SessionID: "s5"})
	h.CloseAll()
	select {
	case cfg := <-ed.hangups:
		ed.hangups <- cfg
	default:
		t.Fatal("CloseAll returned before the closing session's hang-up exec was started")
	}
	ed.expectHangup(t, "s5")
}

func TestShellTransport_CloseAllHangsUpBeforeReturning(t *testing.T) {
	ed := newExecDaemon(t, nil)
	h, events := newShellUnderTest(t, ed)

	h.HandleCommand(context.Background(), types.ShellSessionCommand{Action: "start", ContainerID: shellContainerID, SessionID: "s4"})
	if ev := events.next(t); ev.Action != "started" {
		t.Fatalf("%+v", ev)
	}

	h.CloseAll()
	select {
	case cfg := <-ed.hangups:
		ed.hangups <- cfg
	default:
		t.Fatal("CloseAll returned before the hang-up exec was started")
	}
	ed.expectHangup(t, "s4")
}

func TestShellTransport_AttachCancelledBefore101(t *testing.T) {
	release := make(chan struct{})
	ed := newExecDaemon(t, release)
	dc := newTransportDockerClient(t, ed.Daemon)

	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		err  error
		conn net.Conn
	}
	done := make(chan result, 1)
	go func() {
		resp, err := dc.ExecAttach(ctx, shellExecID, true)
		done <- result{err: err, conn: resp.Conn}
	}()

	select {
	case <-ed.startSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("exec start never reached the daemon")
	}
	cancel()

	var res result
	select {
	case res = <-done:
	case <-time.After(time.Second):
		t.Fatal("ExecAttach did not return on cancel before the 101")
	}
	if res.err == nil {
		t.Fatal("ExecAttach succeeded after its context was cancelled")
	}
	if res.conn != nil {
		res.conn.Close()
	}

	close(release)
	waitFor(t, "hijack goroutines to drain", func() bool {
		return !goroutinesMatch("setupHijackConn", "(*execDaemon).pump")
	})
}

func TestShellTransport_CloseDuringAttachIsSilent(t *testing.T) {
	release := make(chan struct{})
	ed := newExecDaemon(t, release)
	h, events := newShellUnderTest(t, ed)
	ctx := context.Background()

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "start", ContainerID: shellContainerID, SessionID: "s3"})
	select {
	case <-ed.startSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("exec start never reached the daemon")
	}
	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "close", SessionID: "s3"})
	close(release)

	waitFor(t, "the session goroutine to exit", func() bool {
		return !goroutinesMatch("(*ShellHandler).runShellSession", "setupHijackConn")
	})
	select {
	case ev := <-events.ch:
		t.Fatalf("backend got %+v for a session it had closed", ev)
	case <-time.After(100 * time.Millisecond):
	}
	ed.expectHangup(t, "s3")
}

func goroutinesMatch(needles ...string) bool {
	buf := make([]byte, 1<<20)
	stacks := string(buf[:runtime.Stack(buf, true)])
	for _, n := range needles {
		if strings.Contains(stacks, n) {
			return true
		}
	}
	return false
}
