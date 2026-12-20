package update

import (
	"net/netip"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/sirupsen/logrus"
)

const (
	lanNetworkID     = "1111111111111111111111111111111111111111111111111111111111111111"
	backendNetworkID = "2222222222222222222222222222222222222222222222222222222222222222"
)

func quietLogger() *logrus.Logger {
	log := logrus.New()
	log.SetLevel(logrus.ErrorLevel)
	return log
}

func twoStaticNetworksInspect(networkMode string) *container.InspectResponse {
	return &container.InspectResponse{
		Name:       "/traefik",
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(networkMode)},
	
		Config: &container.Config{Image: "traefik:v3.7"},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"lan": {
					NetworkID:  lanNetworkID,
					IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("192.168.1.99")},
				},
				"backend": {
					NetworkID:  backendNetworkID,
					IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("172.20.0.10")},
				},
			},
		},
	}
}

func TestNetworkModeNetwork(t *testing.T) {
	shortID := lanNetworkID[:12]
	cases := []struct {
		name        string
		networkMode string
		aliasOf     map[string]string
		want        string
	}{
		{"by name", "lan", nil, "lan"},
		{"by full network ID", lanNetworkID, nil, "lan"},
		{"by a dropped short-ID alias", shortID, map[string]string{shortID: "lan"}, "lan"},
		{"default bridge", "bridge", nil, ""},
		{"default", "default", nil, ""},
		{"empty", "", nil, ""},
		{"network the container was disconnected from", "gone", nil, ""},
		{"hex-named disconnected network is not an ID prefix match", lanNetworkID[:4], nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := networkModeNetwork(tc.networkMode, twoStaticNetworksInspect(tc.networkMode).NetworkSettings.Networks, tc.aliasOf)
			if got != tc.want {
				t.Errorf("networkModeNetwork(%q) = %q, want %q", tc.networkMode, got, tc.want)
			}
		})
	}
}

func TestExtractNetworkConfig_NetworkModeByIDPicksThatNetwork(t *testing.T) {
	// Map iteration order is random; repeat so a lucky fallback pick cannot pass.
	for i := 0; i < 50; i++ {
		primary, additional, _, _ := extractNetworkConfig(quietLogger(), twoStaticNetworksInspect(lanNetworkID), false)
		if primary == nil || primary.EndpointsConfig["lan"] == nil {
			t.Fatalf("iteration %d: primary = %+v, want lan", i, primary)
		}
		if additional["backend"] == nil || additional["lan"] != nil {
			t.Fatalf("iteration %d: additional = %+v, want only backend", i, additional)
		}
	}
}

func TestExtractConfig_PrimaryAttach(t *testing.T) {
	cases := []struct {
		name        string
		networkMode string
		want        PrimaryAttach
	}{
		{"mode names the primary", "lan", PrimaryAttachAtCreate},
		{"mode is the primary's ID", lanNetworkID, PrimaryAttachAtCreate},
		{"bridge mode without the bridge attached", "bridge", PrimaryAttachByAPI},
		{"mode network disconnected", "gone", PrimaryAttachByAPI},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extracted, err := ExtractConfig(context.Background(), nil, quietLogger(),
				twoStaticNetworksInspect(tc.networkMode), nil, "traefik:v3.8", nil, nil, nil, false)
			if err != nil {
				t.Fatalf("ExtractConfig: %v", err)
			}
			if extracted.PrimaryAttach != tc.want {
				t.Errorf("PrimaryAttach = %v, want %v", extracted.PrimaryAttach, tc.want)
			}
		})
	}
}

func TestExtractConfig_PrimaryWithoutStaticConfigIsNotFlagged(t *testing.T) {
	inspect := twoStaticNetworksInspect("lan")
	inspect.NetworkSettings.Networks["lan"].IPAMConfig = nil
	extracted, err := ExtractConfig(context.Background(), nil, quietLogger(), inspect, nil, "traefik:v3.8", nil, nil, nil, false)
	if err != nil {
		t.Fatalf("ExtractConfig: %v", err)
	}
	if extracted.NetworkingConfig != nil || extracted.PrimaryAttach != PrimaryAttachByAPI {
		t.Errorf("expected no create-time endpoint, got %+v (attach %v)", extracted.NetworkingConfig, extracted.PrimaryAttach)
	}
}

const bridgeNetworkID = "3333333333333333333333333333333333333333333333333333333333333333"

// onBridgeInspect describes a container started on the default bridge and later connected to
// custom networks; ipOctet 0 means a plain endpoint.
func onBridgeInspect(networkMode string, custom map[string]int) *container.InspectResponse {
	networks := map[string]*network.EndpointSettings{
		"bridge": {NetworkID: bridgeNetworkID, IPAddress: netip.MustParseAddr("172.17.0.2")},
	}
	for name, ipOctet := range custom {
		endpoint := &network.EndpointSettings{NetworkID: strings.Repeat(name[:1], 64)}
		if ipOctet != 0 {
			endpoint.IPAMConfig = &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr(fmt.Sprintf("10.0.%d.9", ipOctet))}
		}
		networks[name] = endpoint
	}
	return &container.InspectResponse{
		Name:       "/app",
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(networkMode)},
	
		Config:          &container.Config{Image: "app:1"},
		NetworkSettings: &container.NetworkSettings{Networks: networks},
	}
}

// A create-time endpoint naming any network other than NetworkMode's replaces the default
// bridge, so on the bridge every custom network is connected after create.
func TestExtractNetworkConfig_OnDefaultBridge(t *testing.T) {
	cases := []struct {
		name        string
		networkMode string
		custom      map[string]int
		wantPrimary string
		wantAttach  PrimaryAttach
		wantExtra   []string
	}{
		{"bridge + static", "bridge", map[string]int{"lan": 1}, "lan", PrimaryAttachAfterCreate, nil},
		{"default + static", "default", map[string]int{"lan": 1}, "lan", PrimaryAttachAfterCreate, nil},
		{"bridge by network ID", bridgeNetworkID, map[string]int{"lan": 1}, "lan", PrimaryAttachAfterCreate, nil},
		{"two static: first by name", "bridge", map[string]int{"lan": 1, "be": 2}, "be", PrimaryAttachAfterCreate, []string{"lan"}},
		{"static preferred over plain", "bridge", map[string]int{"a-plain": 0, "lan": 1}, "lan", PrimaryAttachAfterCreate, []string{"a-plain"}},
		{"plain is connected, not dropped", "bridge", map[string]int{"lan": 0}, "", PrimaryAttachByAPI, []string{"lan"}},
		{"all plain", "bridge", map[string]int{"a": 0, "b": 0}, "", PrimaryAttachByAPI, []string{"a", "b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertNetworkSplit(t, func() *container.InspectResponse { return onBridgeInspect(tc.networkMode, tc.custom) }, false, tc.wantPrimary, tc.wantAttach, tc.wantExtra)
		})
	}
}

// assertNetworkSplit rebuilds the inspect each iteration so map order varies.
func assertNetworkSplit(t *testing.T, inspect func() *container.InspectResponse, isPodman bool, wantPrimary string, wantAttach PrimaryAttach, wantExtra []string) {
	t.Helper()
	for i := 0; i < 50; i++ {
		primary, additional, attach, _ := extractNetworkConfig(quietLogger(), inspect(), isPodman)
		var gotPrimary string
		if primary != nil {
			if len(primary.EndpointsConfig) != 1 {
				t.Fatalf("iteration %d: want one create endpoint, got %v", i, slices.Sorted(maps.Keys(primary.EndpointsConfig)))
			}
			gotPrimary = slices.Sorted(maps.Keys(primary.EndpointsConfig))[0]
		}
		if gotPrimary != wantPrimary || attach != wantAttach {
			t.Fatalf("iteration %d: primary %q attach %v, want %q attach %v", i, gotPrimary, attach, wantPrimary, wantAttach)
		}
		if got := slices.Sorted(maps.Keys(additional)); !slices.Equal(got, wantExtra) {
			t.Fatalf("iteration %d: additional %v, want %v", i, got, wantExtra)
		}
	}
}

// Outside the attached-default-bridge shape nothing attaches a plain fallback network at create,
// so it must be connected afterwards; a configured one is still the create-time primary.
func TestExtractNetworkConfig_Fallback(t *testing.T) {
	cases := []struct {
		name            string
		networkMode     string
		bridgeOnInspect bool
		podman          bool
		custom          map[string]int
		wantPrimary     string
		wantExtra       []string
	}{
		{"mode network disconnected, plain", "gone", false, false, map[string]int{"lan": 0}, "", []string{"lan"}},
		{"bridge disconnected, plain", "bridge", false, false, map[string]int{"lan": 0}, "", []string{"lan"}},
		{"two plain", "gone", false, false, map[string]int{"a": 0, "b": 0}, "", []string{"a", "b"}},
		{"static preferred over plain", "gone", false, false, map[string]int{"a-plain": 0, "lan": 1}, "lan", []string{"a-plain"}},
		{"two static: first by name", "gone", false, false, map[string]int{"lan": 1, "be": 2}, "be", []string{"lan"}},
		{"bridge disconnected, static", "bridge", false, false, map[string]int{"lan": 1}, "lan", nil},
		{"podman default and plain", "bridge", false, true, map[string]int{"podman": 0, "lan": 0}, "", []string{"lan", "podman"}},
		{"podman default and static", "bridge", false, true, map[string]int{"podman": 0, "lan": 1}, "lan", []string{"podman"}},
		{"podman with a bridge entry", "bridge", true, true, map[string]int{"lan": 1}, "lan", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inspect := func() *container.InspectResponse {
				i := onBridgeInspect(tc.networkMode, tc.custom)
				if !tc.bridgeOnInspect {
					delete(i.NetworkSettings.Networks, "bridge")
				}
				return i
			}
			assertNetworkSplit(t, inspect, tc.podman, tc.wantPrimary, PrimaryAttachByAPI, tc.wantExtra)
		})
	}
}

func TestStaticIPMismatch(t *testing.T) {
	want := map[string]*network.EndpointIPAMConfig{
		"lan": {IPv4Address: netip.MustParseAddr("192.168.1.99")},
		"v6":  {IPv6Address: netip.MustParseAddr("fd00::99")},
	}
	ok := func() map[string]*network.EndpointSettings {
		return map[string]*network.EndpointSettings{
			"lan": {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("192.168.1.99")}},
			"v6":  {IPAMConfig: &network.EndpointIPAMConfig{IPv6Address: netip.MustParseAddr("fd00::99")}},
		}
	}

	if err := staticIPMismatch(want, ok()); err != nil {
		t.Errorf("matching config reported mismatch: %v", err)
	}

	cases := []struct {
		name    string
		mutate  func(map[string]*network.EndpointSettings)
		mention string
	}{
		{"IPAM dropped", func(n map[string]*network.EndpointSettings) { n["lan"].IPAMConfig = nil }, "192.168.1.99"},
		{"different IPv4", func(n map[string]*network.EndpointSettings) { n["lan"].IPAMConfig.IPv4Address = netip.MustParseAddr("192.168.1.2") }, "192.168.1.2"},
		{"IPv6 dropped", func(n map[string]*network.EndpointSettings) { n["v6"].IPAMConfig.IPv6Address = netip.Addr{} }, "fd00::99"},
		{"network not attached", func(n map[string]*network.EndpointSettings) { delete(n, "lan") }, "lan"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ok()
			tc.mutate(got)
			err := staticIPMismatch(want, got)
			if err == nil {
				t.Fatal("expected a mismatch error")
			}
			if !strings.Contains(err.Error(), tc.mention) {
				t.Errorf("error %q does not mention %q", err, tc.mention)
			}
		})
	}
}

func TestStaticIPMismatch_NothingRequested(t *testing.T) {
	if err := staticIPMismatch(nil, nil); err != nil {
		t.Errorf("expected nil, got %v", err)
	}
}

// Docker lists a network attached via --network <short id> under both the short ID and its name.
func shortIDDuplicateInspect() *container.InspectResponse {
	shortID := lanNetworkID[:12]
	inspect := twoStaticNetworksInspect(shortID)
	networks := inspect.NetworkSettings.Networks
	delete(networks, "backend")
	alias := *networks["lan"]
	networks[shortID] = &alias
	return inspect
}

func TestExtractNetworkConfig_DuplicateEntriesForOneNetworkCollapse(t *testing.T) {
	for i := 0; i < 50; i++ {
		primary, additional, attach, _ := extractNetworkConfig(quietLogger(), shortIDDuplicateInspect(), false)
		if primary == nil || len(primary.EndpointsConfig) != 1 || primary.EndpointsConfig["lan"] == nil {
			t.Fatalf("iteration %d: primary = %+v, want only lan", i, primary)
		}
		if len(additional) != 0 {
			t.Fatalf("iteration %d: additional = %+v, want none", i, additional)
		}
		if attach != PrimaryAttachAtCreate {
			t.Fatalf("iteration %d: primary should be the NetworkMode network", i)
		}
	}
}

func TestDropNetworkIDAliases_KeepsANameThatIsAlsoAnIDPrefix(t *testing.T) {
	shortID := lanNetworkID[:12]
	for i := 0; i < 50; i++ {
		networks := map[string]*network.EndpointSettings{
			"1":     {NetworkID: lanNetworkID},
			shortID: {NetworkID: lanNetworkID},
		}
		aliasOf := dropNetworkIDAliases(networks)
		if len(networks) != 1 || networks["1"] == nil || aliasOf[shortID] != "1" {
			t.Fatalf("iteration %d: kept %v, aliasOf %v; want only the name \"1\"", i, networks, aliasOf)
		}
	}
}

func TestExtractConfig_HostnameDockerAssignedIsNotCarriedOver(t *testing.T) {
	const id = "0123456789ab0123456789ab0123456789ab0123456789ab0123456789ab0123"
	for hostname, want := range map[string]string{"0123456789ab": "", "web01": "web01"} {
		inspect := twoStaticNetworksInspect("lan")
		inspect.ID = id
		inspect.Config.Hostname = hostname
		extracted, err := ExtractConfig(context.Background(), nil, quietLogger(), inspect, nil, "traefik:v3.8", nil, nil, nil, false)
		if err != nil {
			t.Fatalf("ExtractConfig: %v", err)
		}
		if extracted.Config.Hostname != want {
			t.Errorf("hostname %q: got %q, want %q", hostname, extracted.Config.Hostname, want)
		}
	}
}
