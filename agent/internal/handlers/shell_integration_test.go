//go:build integration

package handlers

import (
	"context"
	"encoding/base64"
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

func TestIntegration_ClosedShellLeavesNoProcesses(t *testing.T) {
	skipIfNoDocker(t)
	name := "dockmon-shell-hangup-test"
	exec.Command("docker", "rm", "-f", name).Run()
	containerID := dockerCLI(t, "run", "-d", "--name", name, "alpine:3.18", "sleep", "600")
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", name).Run() })

	log := logrus.New()
	log.SetOutput(io.Discard)
	dc, err := docker.NewClient(&config.Config{}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dc.Close() })
	events := &shellEvents{ch: make(chan types.ShellDataEvent, 256)}
	h := NewShellHandler(dc, log, events.send)
	ctx := context.Background()

	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "start", ContainerID: containerID, SessionID: "hangup-it"})
	if ev := events.next(t); ev.Action != "started" {
		t.Fatalf("%+v", ev)
	}
	input := "sleep 777 &\nnohup sleep 778 >/dev/null 2>&1 &\n"
	h.HandleCommand(ctx, types.ShellSessionCommand{Action: "data", SessionID: "hangup-it", Data: base64.StdEncoding.EncodeToString([]byte(input))})

	processes := func() string { return dockerCLI(t, "exec", name, "ps", "-o", "args") }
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
	skipIfNoDocker(t)
	name := "dockmon-shell-hangup-race-test"
	exec.Command("docker", "rm", "-f", name).Run()
	containerID := dockerCLI(t, "run", "-d", "--name", name, "alpine:3.18", "sleep", "600")
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", name).Run() })

	log := logrus.New()
	log.SetOutput(io.Discard)
	dc, err := docker.NewClient(&config.Config{}, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dc.Close() })
	events := &shellEvents{ch: make(chan types.ShellDataEvent, 256)}
	h := NewShellHandler(dc, log, events.send)
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		id := "race-" + strconv.Itoa(i)
		h.HandleCommand(ctx, types.ShellSessionCommand{Action: "start", ContainerID: containerID, SessionID: id})
		time.Sleep(time.Duration(i) * 2 * time.Millisecond)
		h.HandleCommand(ctx, types.ShellSessionCommand{Action: "close", SessionID: id})
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		marked := dockerCLI(t, "exec", name, "sh", "-c", `grep -l DOCKMON_SHELL_SESSION= /proc/[0-9]*/environ 2>/dev/null | wc -l`)
		if marked == "0" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s shell processes outlived their sessions", marked)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
