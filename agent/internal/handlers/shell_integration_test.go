//go:build integration

package handlers

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/darthnorse/dockmon-agent/internal/config"
	"github.com/darthnorse/dockmon-agent/internal/docker"
	"github.com/darthnorse/dockmon-agent/pkg/types"
	"github.com/sirupsen/logrus"
)

func dockerCLI(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// newShellIntegration starts a uniquely named alpine container and a shell handler on the real daemon.
func newShellIntegration(t *testing.T) (*ShellHandler, *shellEvents, string) {
	t.Helper()
	skipIfNoDocker(t)
	containerID := dockerCLI(t, "run", "-d", "--name", fmt.Sprintf("dockmon-shell-it-%d", time.Now().UnixNano()), "alpine:3.18", "sleep", "600")
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", containerID).Run() })

	log := logrus.New()
	log.SetOutput(io.Discard)
	dc, err := docker.NewClient(&config.Config{}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dc.Close() })
	events := &shellEvents{ch: make(chan types.ShellDataEvent, 256)}
	return NewShellHandler(dc, log, events.send), events, containerID
}

// markedShells counts the container's processes that still carry a session marker.
func markedShells(t *testing.T, containerID string) string {
	t.Helper()
	return dockerCLI(t, "exec", containerID, "sh", "-c", `grep -l DOCKMON_SHELL_SESSION= /proc/[0-9]*/environ 2>/dev/null | wc -l`)
}

func TestIntegration_ClosedShellLeavesNoProcesses(t *testing.T) {
	h, events, containerID := newShellIntegration(t)
	ctx := context.Background()

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "start", ContainerID: containerID, SessionID: "hangup-it"})
	if ev := events.next(t); ev.Action != "started" {
		t.Fatalf("%+v", ev)
	}
	input := "sleep 777 &\nnohup sleep 778 >/dev/null 2>&1 &\n"
	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "data", SessionID: "hangup-it", Data: base64.StdEncoding.EncodeToString([]byte(input))})

	processes := func() string { return dockerCLI(t, "exec", containerID, "ps", "-o", "args") }
	waitForProcesses := func(what string, cond func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !cond(processes()) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s; processes:\n%s", what, processes())
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitForProcesses("the shell's jobs to start", func(ps string) bool {
		return strings.Contains(ps, "sleep 777") && strings.Contains(ps, "sleep 778")
	})

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "close", SessionID: "hangup-it"})
	waitForProcesses("the shell and its job to be hung up", func(ps string) bool {
		for _, line := range strings.Split(ps, "\n") {
			if line == "sh" || line == "bash" || strings.Contains(line, "sleep 777") {
				return false
			}
		}
		return true
	})
	if ps := processes(); !strings.Contains(ps, "sleep 778") {
		t.Errorf("the nohup job did not survive the hang-up; processes:\n%s", ps)
	}
}

func TestIntegration_ShellClosedAtOnceLeavesNoProcesses(t *testing.T) {
	h, _, containerID := newShellIntegration(t)
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		id := "race-" + strconv.Itoa(i)
		h.HandleCommand(ctx, types.ShellSessionCommand{Action: "start", ContainerID: containerID, SessionID: id})
		time.Sleep(time.Duration(i) * 2 * time.Millisecond)
		h.HandleCommand(ctx, types.ShellSessionCommand{Action: "close", SessionID: id})
	}
	waitFor(t, "every session to submit its hang-up", func() bool {
		h.sessionsMu.RLock()
		defer h.sessionsMu.RUnlock()
		return len(h.sessions) == 0
	})

	// Late shells must have had time to spawn, and the hang-up scans time to find them.
	time.Sleep(2 * time.Second)
	deadline := time.Now().Add(shellHangupTimeout + 2*time.Second)
	for markedShells(t, containerID) != "0" {
		if time.Now().After(deadline) {
			t.Fatalf("%s shell processes outlived their sessions", markedShells(t, containerID))
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(shellHangupTimeout)
	if n := markedShells(t, containerID); n != "0" {
		t.Fatalf("%s shell processes appeared after the hang-up scans ended", n)
	}
}
