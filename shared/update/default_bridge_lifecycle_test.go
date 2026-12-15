//go:build integration

package update

import (
	"net/netip"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

type customEndpoint struct {
	ip    string
	alias string
}

// createOnDefaultBridge creates a container with no NetworkMode (the daemon records bridge, or
// default on Docker 24) and connects the custom networks afterwards, like
// `docker run` followed by `docker network connect`.
func (e *lifecycleEnv) createOnDefaultBridge(suffix string, custom map[string]customEndpoint) string {
	e.t.Helper()
	resp, err := e.cli.ContainerCreate(e.ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: lifecycleOldImage, Cmd: []string{"sleep", "600"}},
		HostConfig: &container.HostConfig{},
		Name: e.name(suffix),
	})
	if err != nil {
		e.t.Fatalf("create %s: %v", suffix, err)
	}
	e.connectCustom(resp.ID, custom)
	if _, err := e.cli.ContainerStart(e.ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		e.t.Fatalf("start %s: %v", suffix, err)
	}
	return resp.ID
}

func (e *lifecycleEnv) connectCustom(id string, custom map[string]customEndpoint) {
	e.t.Helper()
	for name, ep := range custom {
		settings := &network.EndpointSettings{}
		if ep.ip != "" {
			settings.IPAMConfig = &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr(ep.ip)}
		}
		if ep.alias != "" {
			settings.Aliases = []string{ep.alias}
		}
		if _, err := e.cli.NetworkConnect(e.ctx, name, client.NetworkConnectOptions{Container: id, EndpointConfig: settings}); err != nil {
			e.t.Fatalf("connect %s: %v", name, err)
		}
	}
}

// assertNetworks checks the container is attached to exactly base plus custom, with each
// requested static IP and alias. A Created container has no address yet, only IPAM.
func (e *lifecycleEnv) assertNetworks(inspect container.InspectResponse, base []string, custom map[string]customEndpoint) {
	e.t.Helper()
	want := slices.Clone(base)
	for name := range custom {
		want = append(want, name)
	}
	got := slices.Sorted(maps.Keys(inspect.NetworkSettings.Networks))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		e.t.Fatalf("networks %v, want %v", got, want)
	}
	for name, ep := range custom {
		attached := inspect.NetworkSettings.Networks[name]
		if ep.ip != "" {
			if attached.IPAMConfig == nil || addrString(attached.IPAMConfig.IPv4Address) != ep.ip {
				e.t.Errorf("%s: want static IP %s, got IPAM %+v", name, ep.ip, attached.IPAMConfig)
			}
			if inspect.State.Running && addrString(attached.IPAddress) != ep.ip {
				e.t.Errorf("%s: want address %s, got %q", name, ep.ip, attached.IPAddress)
			}
		}
		if ep.alias != "" && !slices.Contains(attached.Aliases, ep.alias) {
			e.t.Errorf("%s: alias %s lost, aliases %v", name, ep.alias, attached.Aliases)
		}
	}
}

// A create-time endpoint for a custom network replaces the default bridge, and a fallback
// primary without static config used to be dropped entirely.
func TestLifecycle_DefaultBridgeKeptWithCustomNetworks(t *testing.T) {
	shapes := []struct {
		name   string
		custom func(lan, be, plain string, octet int) map[string]customEndpoint
	}{
		{"static with alias", func(lan, _, _ string, o int) map[string]customEndpoint {
			return map[string]customEndpoint{lan: {ip: fmt.Sprintf("172.28.%d.99", o), alias: "web"}}
		}},
		{"two static", func(lan, be, _ string, o int) map[string]customEndpoint {
			return map[string]customEndpoint{
				lan: {ip: fmt.Sprintf("172.28.%d.99", o)},
				be:  {ip: fmt.Sprintf("172.29.%d.10", o)},
			}
		}},
		{"plain", func(lan, _, _ string, _ int) map[string]customEndpoint {
			return map[string]customEndpoint{lan: {}}
		}},
		{"plain and static", func(lan, _, plain string, o int) map[string]customEndpoint {
			return map[string]customEndpoint{lan: {ip: fmt.Sprintf("172.28.%d.99", o)}, plain: {}}
		}},
	}
	for _, legacy := range []bool{false, true} {
		for _, shape := range shapes {
			t.Run(fmt.Sprintf("%s/legacyNetworking=%v", shape.name, legacy), func(t *testing.T) {
				env := newLifecycleEnv(t)
				env.legacyNetworking = legacy
				octet := testSubnetOctet()
				lan := env.createNetwork("lan", fmt.Sprintf("172.28.%d.0/24", octet))
				be := env.createNetwork("be", fmt.Sprintf("172.29.%d.0/24", octet))
				plain := env.createNetwork("plain", fmt.Sprintf("172.30.%d.0/24", octet))
				custom := shape.custom(lan, be, plain, octet)

				env.createOnDefaultBridge("app", custom)
				t.Logf("NetworkMode before update: %s", env.inspectByName("app").HostConfig.NetworkMode)

				run := env.update(env.inspectByName("app").ID, lifecycleNewImage)
				if !run.result.Success {
					t.Fatalf("update failed: %s", run.result.Error)
				}
				after := env.inspectByName("app")
				env.assertNetworks(after, []string{"bridge"}, custom)
				env.restartAndAssertNetworks(after.ID, []string{"bridge"}, custom)
				env.assertNoLeftovers("app")
			})
		}
	}
}

func TestLifecycle_DefaultBridgeProviderRollbackRestoresNetworksAndDependent(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacyNetworking=%v", legacy), func(t *testing.T) {
			env := newLifecycleEnv(t)
			env.legacyNetworking = legacy
			octet := testSubnetOctet()
			lan := env.createNetwork("lan", fmt.Sprintf("172.28.%d.0/24", octet))
			custom := map[string]customEndpoint{lan: {ip: fmt.Sprintf("172.28.%d.99", octet)}}
			providerID := env.createOnDefaultBridge("provider", custom)
			dependentID := env.create(containerSpec{suffix: "dependent", networkMode: "container:" + providerID})

			run := env.updateWithHook(providerID, lifecycleNewImage, func(stage string) {
				if stage == StageStarting {
					created := env.inspectByName("provider")
					env.assertNetworks(created, []string{"bridge"}, custom)
					if _, err := env.cli.ContainerRemove(env.ctx, created.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
						t.Fatalf("remove new provider: %v", err)
					}
				}
			})

			if run.result.Success || !run.result.RolledBack {
				t.Fatalf("expected a rolled back failure: success=%v rolledBack=%v error=%s", run.result.Success, run.result.RolledBack, run.result.Error)
			}
			provider := env.inspectByName("provider")
			if provider.ID != providerID || !provider.State.Running {
				t.Fatalf("provider not restored: id=%s running=%v", provider.ID[:12], provider.State.Running)
			}
			env.assertNetworks(provider, []string{"bridge"}, custom)
			if !env.hasNetwork(dependentID) {
				t.Error("dependent lost its network after rollback")
			}
		})
	}
}

func (e *lifecycleEnv) restartAndAssertNetworks(id string, base []string, custom map[string]customEndpoint) {
	e.t.Helper()
	if _, err := e.cli.ContainerRestart(e.ctx, id, client.ContainerRestartOptions{}); err != nil {
		e.t.Fatalf("updated container cannot restart: %v", err)
	}
	restartedResult, err := e.cli.ContainerInspect(e.ctx, id, client.ContainerInspectOptions{})
	restarted := restartedResult.Container
	if err != nil {
		e.t.Fatalf("inspect after restart: %v", err)
	}
	e.assertNetworks(restarted, base, custom)
}

// Outside the default-bridge shape a fallback network without static config used to be dropped.
// The network NetworkMode names comes back on the replacement unless a configured fallback is
// sent at create (API >= 1.44); that re-attachment is unchanged here.
func TestLifecycle_FallbackPlainNetworksKept(t *testing.T) {
	shapes := []struct {
		name string
		// bridgeDisconnected starts the container on the default bridge and disconnects it;
		// otherwise NetworkMode names a custom network that is disconnected.
		bridgeDisconnected bool
		extra              func(lan, other string, octet int) map[string]customEndpoint
	}{
		{"bridge disconnected, plain", true, nil},
		{"mode network disconnected, plain", false, nil},
		{"mode network disconnected, two plain", false, func(_, other string, _ int) map[string]customEndpoint {
			return map[string]customEndpoint{other: {}}
		}},
		{"mode network disconnected, static and plain", false, func(lan, _ string, o int) map[string]customEndpoint {
			return map[string]customEndpoint{lan: {ip: fmt.Sprintf("172.28.%d.99", o)}}
		}},
	}
	for _, legacy := range []bool{false, true} {
		for _, shape := range shapes {
			t.Run(fmt.Sprintf("%s/legacyNetworking=%v", shape.name, legacy), func(t *testing.T) {
				env := newLifecycleEnv(t)
				env.legacyNetworking = legacy
				octet := testSubnetOctet()
				lan := env.createNetwork("lan", fmt.Sprintf("172.28.%d.0/24", octet))
				other := env.createNetwork("other", fmt.Sprintf("172.29.%d.0/24", octet))
				plain := env.createNetwork("plain", fmt.Sprintf("172.30.%d.0/24", octet))
				custom := map[string]customEndpoint{plain: {}}
				if shape.extra != nil {
					maps.Copy(custom, shape.extra(lan, other, octet))
				}

				var id string
				var base []string
				if shape.bridgeDisconnected {
					id = env.createOnDefaultBridge("app", custom)
					if _, err := env.cli.NetworkDisconnect(env.ctx, "bridge", client.NetworkDisconnectOptions{Container: id, Force: true}); err != nil {
						t.Fatalf("disconnect bridge: %v", err)
					}
					base = []string{"bridge"}
				} else {
					gone := env.createNetwork("gone", fmt.Sprintf("172.31.%d.0/24", octet))
					id = env.create(containerSpec{suffix: "app", networkMode: gone})
					env.connectCustom(id, custom)
					if _, err := env.cli.NetworkDisconnect(env.ctx, gone, client.NetworkDisconnectOptions{Container: id, Force: true}); err != nil {
						t.Fatalf("disconnect %s: %v", gone, err)
					}
					base = []string{gone}
					createTimeEndpoints := !legacy && DetectOptions(env.ctx, env.cli, env.log).SupportsNetworkingConfig
					if _, static := custom[lan]; static && createTimeEndpoints {
						base = nil
					}
				}

				run := env.update(id, lifecycleNewImage)
				if !run.result.Success {
					t.Fatalf("update failed: %s", run.result.Error)
				}
				after := env.inspectByName("app")
				env.assertNetworks(after, base, custom)
				env.restartAndAssertNetworks(after.ID, base, custom)
				env.assertNoLeftovers("app")
			})
		}
	}
}
