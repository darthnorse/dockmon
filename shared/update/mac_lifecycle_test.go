//go:build integration

package update

import (
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	sharedDocker "github.com/darthnorse/dockmon-shared/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
)

// Below API 1.44 the create transport moves the endpoint MAC to the top-level field.
func (e *lifecycleEnv) createWithMAC(suffix, netName, mac string, unhealthy bool) string {
	e.t.Helper()
	cfg := &container.Config{Image: lifecycleOldImage, Cmd: []string{"sleep", "600"}}
	if unhealthy {
		cfg.Healthcheck = &container.HealthConfig{
			Test:     []string{"CMD-SHELL", "exit 1"},
			Interval: time.Second,
			Timeout:  time.Second,
			Retries:  1,
		}
	}
	endpoint := &network.EndpointSettings{}
	endpoint.MacAddress = mustMAC(mac)
	creator := e.cli
	if e.legacyAPI() && mac != "" {
		legacy, err := sharedDocker.LegacyMACClient(e.cli, nil, nil)
		if err != nil {
			e.t.Fatal(err)
		}
		defer legacy.Close()
		creator = legacy
	}
	resp, err := creator.ContainerCreate(e.ctx, client.ContainerCreateOptions{
		Config: cfg,
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(netName)},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{netName: endpoint}},
		Name: e.name(suffix),
	})
	if err != nil {
		e.t.Fatalf("create %s: %v", suffix, err)
	}
	if _, err := e.cli.ContainerStart(e.ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		e.t.Fatalf("start %s: %v", suffix, err)
	}
	return resp.ID
}

func (e *lifecycleEnv) legacyAPI() bool {
	return versions.LessThan(e.cli.ClientVersion(), "1.44")
}

func (e *lifecycleEnv) endpointMAC(suffix, netName string) (mac, ip string) {
	e.t.Helper()
	endpoint := e.inspectByName(suffix).NetworkSettings.Networks[netName]
	if endpoint == nil {
		e.t.Fatalf("%s: not attached to %s", suffix, netName)
	}
	return endpoint.MacAddress.String(), addrString(endpoint.IPAddress)
}

func testMAC(octet int) string {
	return fmt.Sprintf("02:42:dc:%02x:%02x:%02x", octet, time.Now().UnixNano()%256, 0x5a)
}

func TestLifecycle_ExplicitMACOnUpdate(t *testing.T) {
	env := newLifecycleEnv(t)
	octet := testSubnetOctet()
	lan := env.createNetwork("lan", fmt.Sprintf("172.30.%d.0/24", octet))
	mac := testMAC(octet)
	env.createWithMAC("mac", lan, mac, false)
	if got, _ := env.endpointMAC("mac", lan); got != mac {
		t.Fatalf("precondition: created with MAC %s, inspect shows %s", mac, got)
	}

	run := env.update(env.inspectByName("mac").ID, lifecycleNewImage)
	if !run.result.Success {
		t.Fatalf("update failed: %s", run.result.Error)
	}

	if got, _ := env.endpointMAC("mac", lan); got != mac {
		t.Errorf("API %s: want MAC %s kept, got %s", env.cli.ClientVersion(), mac, got)
	}
	env.assertNoLeftovers("mac")
}

func TestLifecycle_ExplicitMACKeptOnRollback(t *testing.T) {
	env := newLifecycleEnv(t)
	octet := testSubnetOctet()
	lan := env.createNetwork("lan", fmt.Sprintf("172.30.%d.0/24", octet))
	mac := testMAC(octet)
	id := env.createWithMAC("mac", lan, mac, true)

	run := env.update(id, lifecycleNewImage)
	if run.result.Success || !run.result.RolledBack {
		t.Fatalf("expected a rolled back failure: success=%v rolledBack=%v error=%s", run.result.Success, run.result.RolledBack, run.result.Error)
	}

	restored := env.inspectByName("mac")
	if restored.ID != id || !restored.State.Running {
		t.Fatalf("container not restored: id=%s running=%v", restored.ID[:12], restored.State.Running)
	}
	if got, _ := env.endpointMAC("mac", lan); got != mac {
		t.Errorf("want MAC %s after rollback, got %s", mac, got)
	}
	env.assertNoLeftovers("mac")
}

func TestLifecycle_AutoAssignedMACIsNotPinned(t *testing.T) {
	env := newLifecycleEnv(t)
	lan := env.createNetwork("lan", fmt.Sprintf("172.30.%d.0/24", testSubnetOctet()))
	env.createWithMAC("mac", lan, "", false)
	before, beforeIP := env.endpointMAC("mac", lan)
	ipDerived := before == ipDerivedMAC(t, beforeIP)

	run := env.update(env.inspectByName("mac").ID, lifecycleNewImage)
	if !run.result.Success {
		t.Fatalf("update failed: %s", run.result.Error)
	}

	after, err := env.cli.ContainerInspect(env.ctx, env.inspectByName("mac").ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if configured, err := readConfiguredMAC(env.ctx, env.cli, after); err != nil || len(configured) != 0 {
		t.Errorf("an auto-assigned MAC must not become configured, Config.MacAddress=%s (err %v)", configured, err)
	}
	got, ip := env.endpointMAC("mac", lan)
	if ipDerived {
		// Docker 25 and older derive the MAC from the IPv4 address, so it only looks kept when the IP is reused.
		if want := ipDerivedMAC(t, ip); got != want {
			t.Errorf("API %s: want the IP-derived MAC %s for %s, got %s", env.cli.ClientVersion(), want, ip, got)
		}
	} else if got == before {
		t.Errorf("API %s: auto-assigned MAC %s was carried over; today the daemon assigns a new one", env.cli.ClientVersion(), got)
	}
}

func ipDerivedMAC(t *testing.T, ip string) string {
	t.Helper()
	v4 := net.ParseIP(ip).To4()
	if v4 == nil {
		t.Fatalf("endpoint IP %q is not IPv4", ip)
	}
	return net.HardwareAddr{0x02, 0x42, v4[0], v4[1], v4[2], v4[3]}.String()
}

// createWithSecondaryMAC creates the #266 shape the way compose does: NetworkMode names a plain
// network and the static IP and MAC sit on a second one, sent at create. Below API 1.44 the second
// network is connected after create and carries no MAC, which that API cannot set.
func (e *lifecycleEnv) createWithSecondaryMAC(suffix, primary, secondary, ip, mac string, unhealthy bool) string {
	e.t.Helper()
	cfg := &container.Config{Image: lifecycleOldImage, Cmd: []string{"sleep", "600"}}
	if unhealthy {
		cfg.Healthcheck = &container.HealthConfig{
			Test:     []string{"CMD-SHELL", "exit 1"},
			Interval: time.Second,
			Timeout:  time.Second,
			Retries:  1,
		}
	}
	endpoint := &network.EndpointSettings{IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr(ip)}}
	endpoints := map[string]*network.EndpointSettings{primary: {}}
	if !e.legacyAPI() {
		endpoint.MacAddress = mustMAC(mac)
		endpoints[secondary] = endpoint
	}
	resp, err := e.cli.ContainerCreate(e.ctx, client.ContainerCreateOptions{
		Config:           cfg,
		HostConfig:       &container.HostConfig{NetworkMode: container.NetworkMode(primary)},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: endpoints},
		Name:             e.name(suffix),
	})
	if err != nil {
		e.t.Fatalf("create %s: %v", suffix, err)
	}
	if e.legacyAPI() {
		if _, err := e.cli.NetworkConnect(e.ctx, secondary, client.NetworkConnectOptions{Container: resp.ID, EndpointConfig: endpoint}); err != nil {
			e.t.Fatalf("connect %s to %s: %v", suffix, secondary, err)
		}
	}
	if _, err := e.cli.ContainerStart(e.ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		e.t.Fatalf("start %s: %v", suffix, err)
	}
	return resp.ID
}

func TestLifecycle_SecondaryNetworkMACOnUpdate(t *testing.T) {
	env := newLifecycleEnv(t)
	octet := testSubnetOctet()
	backend := env.createNetwork("backend", fmt.Sprintf("172.29.%d.0/24", octet))
	lan := env.createNetwork("lan", fmt.Sprintf("172.30.%d.0/24", octet))
	ip := fmt.Sprintf("172.30.%d.10", octet)
	mac := testMAC(octet)
	env.createWithSecondaryMAC("mac", backend, lan, ip, mac, false)
	before, _ := env.endpointMAC("mac", lan)
	if !env.legacyAPI() && before != mac {
		t.Fatalf("precondition: connected with MAC %s, inspect shows %s", mac, before)
	}

	run := env.update(env.inspectByName("mac").ID, lifecycleNewImage)
	if !run.result.Success {
		t.Fatalf("update failed: %s", run.result.Error)
	}

	got, gotIP := env.endpointMAC("mac", lan)
	if gotIP != ip {
		t.Errorf("static IP on %s: want %s, got %s", lan, ip, gotIP)
	}
	if env.legacyAPI() {
		if want := ipDerivedMAC(t, gotIP); got != want {
			t.Errorf("API %s: want the IP-derived MAC %s, got %s", env.cli.ClientVersion(), want, got)
		}
	} else if got != mac {
		t.Errorf("API %s: want MAC %s kept on the secondary network, got %s", env.cli.ClientVersion(), mac, got)
	}
	env.assertNoLeftovers("mac")
}

func TestLifecycle_SecondaryNetworkMACKeptOnRollback(t *testing.T) {
	env := newLifecycleEnv(t)
	if env.legacyAPI() {
		t.Skip("a secondary endpoint MAC needs API 1.44")
	}
	octet := testSubnetOctet()
	backend := env.createNetwork("backend", fmt.Sprintf("172.29.%d.0/24", octet))
	lan := env.createNetwork("lan", fmt.Sprintf("172.30.%d.0/24", octet))
	mac := testMAC(octet)
	id := env.createWithSecondaryMAC("mac", backend, lan, fmt.Sprintf("172.30.%d.10", octet), mac, true)

	run := env.update(id, lifecycleNewImage)
	if run.result.Success || !run.result.RolledBack {
		t.Fatalf("expected a rolled back failure: success=%v rolledBack=%v error=%s", run.result.Success, run.result.RolledBack, run.result.Error)
	}

	restored := env.inspectByName("mac")
	if restored.ID != id || !restored.State.Running {
		t.Fatalf("container not restored: id=%s running=%v", restored.ID[:12], restored.State.Running)
	}
	if got, _ := env.endpointMAC("mac", lan); got != mac {
		t.Errorf("want MAC %s after rollback, got %s", mac, got)
	}
	env.assertNoLeftovers("mac")
}
