//go:build integration

package update

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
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
	resp, err := e.cli.ContainerCreate(e.ctx,
		&container.Config{Image: lifecycleOldImage, Cmd: []string{"sleep", "600"}},
		&container.HostConfig{}, nil, nil, e.name(suffix))
	if err != nil {
		e.t.Fatalf("create %s: %v", suffix, err)
	}
	for name, ep := range custom {
		settings := &network.EndpointSettings{}
		if ep.ip != "" {
			settings.IPAMConfig = &network.EndpointIPAMConfig{IPv4Address: ep.ip}
		}
		if ep.alias != "" {
			settings.Aliases = []string{ep.alias}
		}
		if err := e.cli.NetworkConnect(e.ctx, name, resp.ID, settings); err != nil {
			e.t.Fatalf("connect %s: %v", name, err)
		}
	}
	if err := e.cli.ContainerStart(e.ctx, resp.ID, container.StartOptions{}); err != nil {
		e.t.Fatalf("start %s: %v", suffix, err)
	}
	return resp.ID
}

// assertNetworks checks the container is attached to exactly the default bridge plus custom,
// with each requested static IP and alias. A Created container has no address yet, only IPAM.
func (e *lifecycleEnv) assertNetworks(inspect container.InspectResponse, custom map[string]customEndpoint) {
	e.t.Helper()
	want := []string{"bridge"}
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
			if attached.IPAMConfig == nil || attached.IPAMConfig.IPv4Address != ep.ip {
				e.t.Errorf("%s: want static IP %s, got IPAM %+v", name, ep.ip, attached.IPAMConfig)
			}
			if inspect.State.Running && attached.IPAddress != ep.ip {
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
				env.assertNetworks(after, custom)
				if err := env.cli.ContainerRestart(env.ctx, after.ID, container.StopOptions{}); err != nil {
					t.Errorf("updated container cannot restart: %v", err)
				}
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
					env.assertNetworks(created, custom)
					if err := env.cli.ContainerRemove(env.ctx, created.ID, container.RemoveOptions{Force: true}); err != nil {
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
			env.assertNetworks(provider, custom)
			if !env.hasNetwork(dependentID) {
				t.Error("dependent lost its network after rollback")
			}
		})
	}
}
