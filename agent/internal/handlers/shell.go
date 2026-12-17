package handlers

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"sync"
	"time"

	"github.com/darthnorse/dockmon-agent/internal/docker"
	"github.com/darthnorse/dockmon-agent/pkg/types"
	"github.com/moby/moby/client"
	"github.com/sirupsen/logrus"
)

const shellHangupTimeout = 5 * time.Second

// Docker never ends a TTY exec when its attach closes, so a session's processes are hung up
// from a second exec, found by the marker their environment inherited. The scan retries
// because the daemon answers the attach before it spawns the shell.
const shellHangupScript = `found=; i=0; while [ $i -lt 25 ]; do for p in /proc/[0-9]*; do tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -qxF "DOCKMON_SHELL_SESSION=$DOCKMON_KILL_SESSION" && kill -HUP "${p#/proc/}" 2>/dev/null && found=1; done; [ -n "$found" ] && break; i=$((i+1)); sleep 0.2; done; true`

// ShellSession represents an active shell session
type ShellSession struct {
	SessionID   string
	ContainerID string
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	sendEvent   func(string, interface{}) error
	log         *logrus.Logger

	mu     sync.Mutex
	execID string
	conn   client.HijackedResponse
}

// attach stores the exec connection unless the session was closed meanwhile;
// checking under mu orders it against closeConn, so the connection is never orphaned.
func (s *ShellSession) attach(execID string, conn client.HijackedResponse) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		conn.Close()
		return false
	}
	s.execID, s.conn = execID, conn
	return true
}

func (s *ShellSession) closeConn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn.Conn != nil {
		s.conn.Close()
	}
}

func (s *ShellSession) current() (string, net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execID, s.conn.Conn
}

// ShellHandler manages interactive shell sessions
type ShellHandler struct {
	dockerClient *docker.Client
	log          *logrus.Logger
	sendEvent    func(string, interface{}) error

	sessions   map[string]*ShellSession
	sessionsMu sync.RWMutex
}

// NewShellHandler creates a new shell handler
func NewShellHandler(dockerClient *docker.Client, log *logrus.Logger, sendEvent func(string, interface{}) error) *ShellHandler {
	return &ShellHandler{
		dockerClient: dockerClient,
		log:          log,
		sendEvent:    sendEvent,
		sessions:     make(map[string]*ShellSession),
	}
}

// HandleCommand processes a shell session command from the backend
func (h *ShellHandler) HandleCommand(ctx context.Context, cmd types.ShellSessionCommand) {
	switch cmd.Action {
	case "start":
		h.startSession(ctx, cmd.ContainerID, cmd.SessionID)
	case "data":
		h.writeData(cmd.SessionID, cmd.Data)
	case "resize":
		h.resize(cmd.SessionID, cmd.Cols, cmd.Rows)
	case "close":
		h.closeSession(cmd.SessionID)
	default:
		h.log.WithField("action", cmd.Action).Warn("Unknown shell session action")
	}
}

// startSession starts a new shell session for a container
func (h *ShellHandler) startSession(parentCtx context.Context, containerID, sessionID string) {
	h.sessionsMu.Lock()

	// Check if session already exists
	if _, exists := h.sessions[sessionID]; exists {
		h.sessionsMu.Unlock()
		h.log.WithField("session_id", sessionID).Warn("Shell session already exists")
		return
	}

	// Create context for this session
	ctx, cancel := context.WithCancel(parentCtx) // #nosec G118

	session := &ShellSession{
		SessionID:   sessionID,
		ContainerID: containerID,
		ctx:         ctx,
		cancel:      cancel,
		done:        make(chan struct{}),
		sendEvent:   h.sendEvent,
		log:         h.log,
	}

	h.sessions[sessionID] = session
	h.sessionsMu.Unlock()

	// Start shell in goroutine
	go h.runShellSession(session)
}

// runShellSession runs the shell session (blocking)
func (h *ShellHandler) runShellSession(session *ShellSession) {
	defer func() {
		// Clean up session on exit
		h.sessionsMu.Lock()
		if h.sessions[session.SessionID] == session {
			delete(h.sessions, session.SessionID)
		}
		h.sessionsMu.Unlock()

		session.closeConn()
		close(session.done)
	}()

	h.log.WithFields(logrus.Fields{
		"session_id":   session.SessionID,
		"container_id": safeShortID(session.ContainerID),
	}).Info("Starting shell session")

	// Create exec instance with bash (fallback to sh)
	execResp, err := h.dockerClient.ExecCreate(session.ctx, session.ContainerID, docker.ExecConfig{
		Cmd:          []string{"/bin/sh", "-c", "if command -v bash >/dev/null 2>&1; then exec bash; else exec sh; fi"},
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          true,
		Env:          []string{"TERM=xterm-256color", "DOCKMON_SHELL_SESSION=" + session.SessionID},
	})
	if err != nil {
		if session.ctx.Err() != nil {
			return
		}
		h.log.WithError(err).Error("Failed to create exec instance")
		h.sendEvent("shell_data", types.ShellDataEvent{
			SessionID: session.SessionID,
			Action:    "error",
			Error:     "Failed to create shell: " + err.Error(),
		})
		return
	}
	defer h.hangUp(session)

	conn, err := h.dockerClient.ExecAttach(session.ctx, execResp.ID, true)
	if err != nil {
		if session.ctx.Err() != nil {
			return
		}
		h.log.WithError(err).Error("Failed to attach to exec instance")
		h.sendEvent("shell_data", types.ShellDataEvent{
			SessionID: session.SessionID,
			Action:    "error",
			Error:     "Failed to attach to shell: " + err.Error(),
		})
		return
	}
	if !session.attach(execResp.ID, conn) {
		return
	}

	// Notify backend that session started
	h.sendEvent("shell_data", types.ShellDataEvent{
		SessionID: session.SessionID,
		Action:    "started",
	})

	// Read from Docker and send to backend
	h.readLoop(session, conn)

	// Session ended
	h.log.WithField("session_id", session.SessionID).Info("Shell session ended")
	h.sendEvent("shell_data", types.ShellDataEvent{
		SessionID: session.SessionID,
		Action:    "closed",
	})
}

func (h *ShellHandler) hangUp(session *ShellSession) {
	ctx, cancel := context.WithTimeout(context.Background(), shellHangupTimeout)
	defer cancel()
	execResp, err := h.dockerClient.ExecCreate(ctx, session.ContainerID, docker.ExecConfig{
		Cmd: []string{"/bin/sh", "-c", shellHangupScript},
		Env: []string{"DOCKMON_KILL_SESSION=" + session.SessionID},
	})
	if err == nil {
		err = h.dockerClient.ExecStartDetached(ctx, execResp.ID)
	}
	if err != nil {
		h.log.WithError(err).WithField("session_id", session.SessionID).Debug("Failed to hang up shell session processes")
	}
}

// readLoop reads from Docker exec and forwards to backend
func (h *ShellHandler) readLoop(session *ShellSession, conn client.HijackedResponse) {
	buf := make([]byte, 4096)

	for {
		select {
		case <-session.ctx.Done():
			return
		default:
		}

		// Read from Docker
		n, err := conn.Reader.Read(buf)
		if err != nil {
			if err != io.EOF {
				h.log.WithError(err).Debug("Shell read ended")
			}
			return
		}

		if n > 0 {
			// Encode data as base64 and send to backend
			encoded := base64.StdEncoding.EncodeToString(buf[:n])
			if err := h.sendEvent("shell_data", types.ShellDataEvent{
				SessionID: session.SessionID,
				Action:    "data",
				Data:      encoded,
			}); err != nil {
				h.log.WithError(err).Warn("Failed to send shell data to backend")
				return
			}
		}
	}
}

// writeData writes data to a shell session
func (h *ShellHandler) writeData(sessionID, data string) {
	h.sessionsMu.RLock()
	session, exists := h.sessions[sessionID]
	h.sessionsMu.RUnlock()

	if !exists {
		h.log.WithField("session_id", sessionID).Debug("Shell session not found for write")
		return
	}

	// Decode base64 data
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		h.log.WithError(err).Warn("Failed to decode shell input data")
		return
	}

	if _, conn := session.current(); conn != nil {
		if _, err := conn.Write(decoded); err != nil {
			h.log.WithError(err).Warn("Failed to write to shell session")
		}
	}
}

// resize resizes the shell session TTY
func (h *ShellHandler) resize(sessionID string, cols, rows int) {
	h.sessionsMu.RLock()
	session, exists := h.sessions[sessionID]
	h.sessionsMu.RUnlock()

	if !exists {
		h.log.WithField("session_id", sessionID).Debug("Shell session not found for resize")
		return
	}

	execID, _ := session.current()
	if execID == "" {
		return
	}

	if rows <= 0 || cols <= 0 {
		h.log.WithFields(logrus.Fields{"rows": rows, "cols": cols}).Debug("Invalid terminal dimensions for resize")
		return
	}

	err := h.dockerClient.ExecResize(session.ctx, execID, uint(rows), uint(cols))
	if err != nil {
		h.log.WithError(err).Warn("Failed to resize shell session")
	}
}

// closeSession closes a shell session; it stays listed until its goroutine has hung up its processes,
// so CloseAll still waits for it
func (h *ShellHandler) closeSession(sessionID string) {
	h.sessionsMu.RLock()
	session, exists := h.sessions[sessionID]
	h.sessionsMu.RUnlock()

	if exists {
		if session.cancel != nil {
			session.cancel()
		}
		// Cancelling the context does not unblock the hijacked exec connection's
		// blocking Read; closing the conn does, so the read loop can exit.
		session.closeConn()
	}

	h.log.WithField("session_id", sessionID).Info("Shell session closed")
}

// CloseAll closes all active shell sessions and waits, bounded, for their processes to be hung up
func (h *ShellHandler) CloseAll() {
	h.sessionsMu.Lock()
	closing := make([]*ShellSession, 0, len(h.sessions))
	for sessionID, session := range h.sessions {
		closing = append(closing, session)
		if session.cancel != nil {
			session.cancel()
		}
		// Close the hijacked exec connection so the blocked read loop unblocks.
		session.closeConn()
		h.log.WithField("session_id", sessionID).Debug("Closed shell session")
	}
	h.sessionsMu.Unlock()

	deadline := time.After(shellHangupTimeout)
	for _, session := range closing {
		select {
		case <-session.done:
		case <-deadline:
			h.log.Warn("Timed out waiting for shell sessions to end")
			return
		}
	}
	h.log.Info("Closed all shell sessions")
}
