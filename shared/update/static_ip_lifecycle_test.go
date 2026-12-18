//go:build integration

package update

import (
	"net/netip"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

func (e *lifecycleEnv) createNetwork(suffix, subnet string) string {
	e.t.Helper()
	name := e.name(suffix)
	_, err := e.cli.NetworkCreate(e.ctx, name, client.NetworkCreateOptions{
		IPAM: &network.IPAM{Config: []network.IPAMConfig{{Subnet: netip.MustParsePrefix(subnet)}}},
	})
	if err != nil {
		e.t.Fatalf("create network %s: %v", suffix, err)
	}
	e.t.Cleanup(func() {
		e.removeAll()
		if _, err := e.cli.NetworkRemove(e.ctx, name, client.NetworkRemoveOptions{}); err != nil {
			e.t.Logf("cleanup network %s failed: %v", name, err)
		}
	})
	return name
}

func testSubnetOctet() int {
	return 100 + int(time.Now().UnixNano()%100)
}

// Docker < 1.44 silently ignored the static IP when the primary network was connected after
// create, because NetworkMode had already attached it with an empty endpoint.
func TestLifecycle_StaticIPsSurviveUpdate(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacyNetworking=%v", legacy), func(t *testing.T) {
			testStaticIPsSurviveUpdate(t, legacy)
		})
	}
}

func testStaticIPsSurviveUpdate(t *testing.T, legacyNetworking bool) {
	env := newLifecycleEnv(t)
	env.legacyNetworking = legacyNetworking
	octet := testSubnetOctet()
	lan := env.createNetwork("lan", fmt.Sprintf("172.28.%d.0/24", octet))
	backend := env.createNetwork("backend", fmt.Sprintf("172.29.%d.0/24", octet))
	lanIP := fmt.Sprintf("172.28.%d.99", octet)
	backendIP := fmt.Sprintf("172.29.%d.10", octet)

	resp, err := env.cli.ContainerCreate(env.ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: lifecycleOldImage, Cmd: []string{"sleep", "600"}},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(lan)},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			lan: {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr(lanIP)}, Aliases: []string{"web"}},
		}},
		Name: env.name("static"),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := env.cli.NetworkConnect(env.ctx, backend, client.NetworkConnectOptions{Container: resp.ID, EndpointConfig: &network.EndpointSettings{
		IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr(backendIP)},
	}}); err != nil {
		t.Fatalf("connect backend: %v", err)
	}
	if _, err := env.cli.ContainerStart(env.ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatalf("start: %v", err)
	}

	run := env.update(resp.ID, lifecycleNewImage)
	if !run.result.Success {
		t.Fatalf("update failed: %s", run.result.Error)
	}

	nets := env.inspectByName("static").NetworkSettings.Networks
	if got := nets[lan]; got == nil || addrString(got.IPAddress) != lanIP {
		t.Errorf("lan: want IP %s, got %+v", lanIP, got)
	} else if !slices.Contains(got.Aliases, "web") {
		t.Errorf("lan: alias web lost, aliases %v", got.Aliases)
	}
	if got := nets[backend]; got == nil || addrString(got.IPAddress) != backendIP {
		t.Errorf("backend: want IP %s, got %+v", backendIP, got)
	}
	env.assertNoLeftovers("static")
}

// A container started with --network <short network id> lists that network under both the short
// ID and its name in inspect.
func TestLifecycle_ShortNetworkIDWithStaticIPSurvivesUpdate(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacyNetworking=%v", legacy), func(t *testing.T) {
			env := newLifecycleEnv(t)
			env.legacyNetworking = legacy
			octet := testSubnetOctet()
			lan := env.createNetwork("lan", fmt.Sprintf("172.28.%d.0/24", octet))
			lanIP := fmt.Sprintf("172.28.%d.99", octet)
			netInfo, err := env.cli.NetworkInspect(env.ctx, lan, client.NetworkInspectOptions{})
			if err != nil {
				t.Fatalf("inspect network: %v", err)
			}
			shortID := netInfo.Network.ID[:12]

			resp, err := env.cli.ContainerCreate(env.ctx, client.ContainerCreateOptions{
				Config: &container.Config{Image: lifecycleOldImage, Cmd: []string{"sleep", "600"}},
				HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(shortID)},
				NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
					shortID: {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr(lanIP)}},
				}},
				Name: env.name("shortid"),
			})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if _, err := env.cli.ContainerStart(env.ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
				t.Fatalf("start: %v", err)
			}
			run := env.update(resp.ID, lifecycleNewImage)
			if !run.result.Success {
				t.Fatalf("update failed: %s", run.result.Error)
			}
			after := env.inspectByName("shortid")
			var keys []string
			for key, ep := range after.NetworkSettings.Networks {
				if ep.NetworkID == netInfo.Network.ID {
					keys = append(keys, key)
				}
			}
			if len(keys) != 1 || keys[0] != lan {
				t.Fatalf("want the network listed once as %s, got %v", lan, keys)
			}
			if ip := addrString(after.NetworkSettings.Networks[lan].IPAddress); ip != lanIP {
				t.Errorf("want IP %s on %s, got %q", lanIP, lan, ip)
			}
			// Docker cannot restart a container that lists one network under two keys.
			if _, err := env.cli.ContainerRestart(env.ctx, after.ID, client.ContainerRestartOptions{}); err != nil {
				t.Errorf("updated container cannot restart: %v", err)
			}
			env.assertNoLeftovers("shortid")
		})
	}
}
