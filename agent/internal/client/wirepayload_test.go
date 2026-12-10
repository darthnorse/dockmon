package client

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/darthnorse/dockmon-agent/internal/dockertest"
	"github.com/darthnorse/dockmon-agent/pkg/types"
)

var updateGolden = flag.Bool("update", false, "rewrite golden wire-payload files")

// The backend parses these frames; the goldens freeze what the agent puts on
// the wire for real Docker 24 and Docker 29 daemon responses.

func TestWirePayload_ListContainers(t *testing.T) {
	for _, e := range dockertest.Engines {
		t.Run(e.Dir, func(t *testing.T) {
			frame := listContainersFrame(t, e)
			checkGolden(t, "list_containers_"+e.Dir+".json", frame)
		})
	}
}

func TestWirePayload_InspectContainer(t *testing.T) {
	for _, e := range dockertest.Engines {
		for _, name := range []string{"ports", "static", "created"} {
			t.Run(e.Dir+"/"+name, func(t *testing.T) {
				frame := inspectFrame(t, e, "agentpre-fixture-"+name)
				checkGolden(t, "inspect_"+name+"_"+e.Dir+".json", frame)
			})
		}
	}
}

func TestWirePayload_ListContainers_FieldsBackendReads(t *testing.T) {
	for _, e := range dockertest.Engines {
		t.Run(e.Dir, func(t *testing.T) {
			var msg struct {
				Type    string
				ID      string
				Payload []map[string]any
			}
			decode(t, listContainersFrame(t, e), &msg)
			if msg.Type != "response" || msg.ID != "cmd-list" {
				t.Fatalf("envelope: type=%q id=%q", msg.Type, msg.ID)
			}
			ports := byName(t, msg.Payload, "/agentpre-fixture-ports")

			gotIPs := map[string]bool{}
			for _, p := range ports["Ports"].([]any) {
				pm := p.(map[string]any)
				ip, has := pm["IP"]
				if pm["PrivatePort"].(float64) == 9000 {
					if has {
						t.Errorf("unpublished port carries IP %q; today it is omitted", ip)
					}
					if _, hasPub := pm["PublicPort"]; hasPub {
						t.Errorf("unpublished port carries PublicPort")
					}
					continue
				}
				gotIPs[ip.(string)] = true
			}
			for _, want := range []string{"0.0.0.0", "::", "127.0.0.1"} {
				if !gotIPs[want] {
					t.Errorf("published port IP %q missing; got %v", want, gotIPs)
				}
			}

			if _, has := ports["Health"]; has {
				t.Errorf("list payload carries Health; today the SDK summary drops it")
			}
			if ports["State"] != "running" || ports["Status"] == "" {
				t.Errorf("state/status: %v / %v", ports["State"], ports["Status"])
			}
			// The Docker 24 image was loaded from a tarball, so it has no digests.
			wantDigests := map[string]int{"docker24": 0, "docker29": 1}[e.Dir]
			if digests, ok := ports["RepoDigests"].([]any); !ok || len(digests) != wantDigests {
				t.Errorf("RepoDigests: %v, want %d entries (an empty list, never null)", ports["RepoDigests"], wantDigests)
			}
			if ports["StartedAt"] == "" || ports["StartedAt"] == nil {
				t.Errorf("StartedAt missing")
			}
			if env, ok := ports["Env"].(map[string]any); !ok || env["PATH"] == nil {
				t.Errorf("Env not a parsed map: %v", ports["Env"])
			}

			static := byName(t, msg.Payload, "/agentpre-fixture-static")
			nets := static["NetworkSettings"].(map[string]any)["Networks"].(map[string]any)
			ep := nets["agentpre-fixture-net"].(map[string]any)
			if ep["IPAddress"] != "172.31.250.10" {
				t.Errorf("static IPAddress: %v", ep["IPAddress"])
			}
			if ipam, _ := ep["IPAMConfig"].(map[string]any); ipam["IPv4Address"] != "172.31.250.10" {
				t.Errorf("static IPAMConfig: %v", ep["IPAMConfig"])
			}

			created := byName(t, msg.Payload, "/agentpre-fixture-created")
			if _, has := created["StartedAt"]; has {
				t.Errorf("never-started container carries StartedAt %v", created["StartedAt"])
			}
		})
	}
}

func TestWirePayload_Inspect_FieldsBackendReads(t *testing.T) {
	for _, e := range dockertest.Engines {
		t.Run(e.Dir, func(t *testing.T) {
			var msg map[string]any
			decode(t, inspectFrame(t, e, "agentpre-fixture-ports"), &msg)
			if msg["success"] != true || msg["correlation_id"] != "op-inspect" {
				t.Fatalf("envelope: %v", msg)
			}
			ctr := msg["container"].(map[string]any)

			bindings := ctr["HostConfig"].(map[string]any)["PortBindings"].(map[string]any)
			b80 := bindings["80/tcp"].([]any)[0].(map[string]any)
			if hostIP, has := b80["HostIp"]; !has || hostIP != "" {
				t.Errorf("PortBindings 80/tcp HostIp: present=%v value=%v; today it is an explicit empty string", has, hostIP)
			}

			ns := ctr["NetworkSettings"].(map[string]any)
			published := ns["Ports"].(map[string]any)["80/tcp"].([]any)
			var ips []string
			for _, p := range published {
				ips = append(ips, p.(map[string]any)["HostIp"].(string))
			}
			if !reflect.DeepEqual(ips, []string{"0.0.0.0", "::"}) {
				t.Errorf("NetworkSettings.Ports 80/tcp HostIps: %v", ips)
			}
			if v, has := ns["Ports"].(map[string]any)["9000/tcp"]; !has || v != nil {
				t.Errorf("unpublished 9000/tcp: present=%v value=%v; today it is null", has, v)
			}

			// Docker 24 sends the legacy top-level fields; Docker 29 does not,
			// but the old SDK type re-emits them as empty strings.
			wantIP := map[string]string{"docker24": "172.18.0.2", "docker29": ""}[e.Dir]
			if ip, has := ns["IPAddress"]; !has || ip != wantIP {
				t.Errorf("NetworkSettings.IPAddress: present=%v value=%v want %q", has, ip, wantIP)
			}
			if _, has := ns["Gateway"]; !has {
				t.Errorf("NetworkSettings.Gateway missing")
			}

			health := ctr["State"].(map[string]any)["Health"].(map[string]any)
			if health["Status"] != "healthy" {
				t.Errorf("State.Health.Status: %v", health["Status"])
			}
		})
	}
}

func listContainersFrame(t *testing.T, e dockertest.Engine) []byte {
	t.Helper()
	d := dockertest.NewEngine(t, e)
	sink, conn := newBackendSink(t)
	c := &WebSocketClient{docker: newDockerClient(t, d), log: quietLogger(), conn: conn}
	c.handleMessage(context.Background(), &types.Message{Type: "command", ID: "cmd-list", Command: "list_containers"})
	return sink.next(t)
}

func inspectFrame(t *testing.T, e dockertest.Engine, name string) []byte {
	t.Helper()
	d := dockertest.NewEngine(t, e)
	sink, conn := newBackendSink(t)
	c := &WebSocketClient{docker: newDockerClient(t, d), log: quietLogger(), conn: conn}
	c.handleMessage(context.Background(), &types.Message{
		Type:    "container_operation",
		ID:      "op-inspect",
		Payload: map[string]any{"action": "inspect", "container_id": name},
	})
	return sink.next(t)
}

func byName(t *testing.T, list []map[string]any, name string) map[string]any {
	t.Helper()
	for _, c := range list {
		if names, _ := c["Names"].([]any); len(names) > 0 && names[0] == name {
			return c
		}
	}
	t.Fatalf("container %s not in payload", name)
	return nil
}

func decode(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("decode frame: %v\n%s", err, b)
	}
}

func checkGolden(t *testing.T, name string, frame []byte) {
	t.Helper()
	path := filepath.Join("testdata", "wire", name)
	var got any
	decode(t, frame, &got)
	if env, ok := got.(map[string]any); ok {
		if ts, has := env["timestamp"].(string); has {
			if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
				t.Errorf("envelope timestamp %q: %v", ts, err)
			}
			env["timestamp"] = "<timestamp>"
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(got); err != nil {
		t.Fatal(err)
	}
	pretty := buf.Bytes()
	if *updateGolden {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, pretty, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	var want any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("decode golden: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("wire payload differs from %s\n--- got ---\n%s", path, pretty)
	}
}
