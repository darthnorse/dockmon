//go:build integration

package update

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/versions"
)

// The old SDK drops Config.MacAddress on API >= 1.44 and only accepts an endpoint MAC from 1.44 on.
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
	if mac != "" {
		if e.legacyAPI() {
			cfg.MacAddress = mac
		} else {
			endpoint.MacAddress = mac
		}
	}
	resp, err := e.cli.ContainerCreate(e.ctx, cfg,
		&container.HostConfig{NetworkMode: container.NetworkMode(netName)},
		&network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{netName: endpoint}},
		nil, e.name(suffix))
	if err != nil {
		e.t.Fatalf("create %s: %v", suffix, err)
	}
	if err := e.cli.ContainerStart(e.ctx, resp.ID, container.StartOptions{}); err != nil {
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
	return endpoint.MacAddress, endpoint.IPAddress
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

	got, _ := env.endpointMAC("mac", lan)
	if env.legacyAPI() {
		if got != mac {
			t.Errorf("API %s: want MAC %s kept, got %s", env.cli.ClientVersion(), mac, got)
		}
	} else if got == mac {
		// Today's defect: Config.MacAddress is cleared by the SDK and buildEndpointConfig does not copy
		// the endpoint MAC. Flip this assertion when the MAC is preserved on API >= 1.44.
		t.Errorf("API %s: explicit MAC %s now survives the update; today it is lost", env.cli.ClientVersion(), mac)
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
	before, _ := env.endpointMAC("mac", lan)

	run := env.update(env.inspectByName("mac").ID, lifecycleNewImage)
	if !run.result.Success {
		t.Fatalf("update failed: %s", run.result.Error)
	}

	after := env.inspectByName("mac")
	if after.Config.MacAddress != "" {
		t.Errorf("an auto-assigned MAC must not become configured, Config.MacAddress=%s", after.Config.MacAddress)
	}
	got, ip := env.endpointMAC("mac", lan)
	if env.legacyAPI() {
		// Docker < 25 derives the MAC from the IPv4 address, so it only looks kept when the IP is reused.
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
