package update

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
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

func twoStaticNetworksInspect(networkMode string) *types.ContainerJSON {
	return &types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{
			Name:       "/traefik",
			HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(networkMode)},
		},
		Config: &container.Config{Image: "traefik:v3.7"},
		NetworkSettings: &types.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"lan": {
					NetworkID:  lanNetworkID,
					IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: "192.168.1.99"},
				},
				"backend": {
					NetworkID:  backendNetworkID,
					IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: "172.20.0.10"},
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
		primary, additional, _ := extractNetworkConfig(quietLogger(), twoStaticNetworksInspect(lanNetworkID), false)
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
				twoStaticNetworksInspect(tc.networkMode), "traefik:v3.8", nil, nil, nil, false)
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
	extracted, err := ExtractConfig(context.Background(), nil, quietLogger(), inspect, "traefik:v3.8", nil, nil, nil, false)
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
func onBridgeInspect(networkMode string, custom map[string]int) *types.ContainerJSON {
	networks := map[string]*network.EndpointSettings{
		"bridge": {NetworkID: bridgeNetworkID, IPAddress: "172.17.0.2"},
	}
	for name, ipOctet := range custom {
		endpoint := &network.EndpointSettings{NetworkID: strings.Repeat(name[:1], 64)}
		if ipOctet != 0 {
			endpoint.IPAMConfig = &network.EndpointIPAMConfig{IPv4Address: fmt.Sprintf("10.0.%d.9", ipOctet)}
		}
		networks[name] = endpoint
	}
	return &types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{
			Name:       "/app",
			HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(networkMode)},
		},
		Config:          &container.Config{Image: "app:1"},
		NetworkSettings: &types.NetworkSettings{Networks: networks},
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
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
			for i := 0; i < 50; i++ {
				primary, additional, attach := extractNetworkConfig(quietLogger(), onBridgeInspect(tc.networkMode, tc.custom), false)
				var gotPrimary string
				if primary != nil {
					if len(primary.EndpointsConfig) != 1 {
						t.Fatalf("iteration %d: want one create endpoint, got %v", i, sortedKeys(primary.EndpointsConfig))
					}
					gotPrimary = sortedKeys(primary.EndpointsConfig)[0]
				}
				if gotPrimary != tc.wantPrimary || attach != tc.wantAttach {
					t.Fatalf("iteration %d: primary %q attach %v, want %q attach %v", i, gotPrimary, attach, tc.wantPrimary, tc.wantAttach)
				}
				if got := sortedKeys(additional); !slices.Equal(got, tc.wantExtra) {
					t.Fatalf("iteration %d: additional %v, want %v", i, got, tc.wantExtra)
				}
			}
		})
	}
}

// Outside the attached-default-bridge shape the fallback keeps its earlier behaviour.
func TestExtractNetworkConfig_FallbackOffDefaultBridgeUnchanged(t *testing.T) {
	podman := onBridgeInspect("bridge", map[string]int{"lan": 1})
	if _, _, attach := extractNetworkConfig(quietLogger(), podman, true); attach != PrimaryAttachByAPI {
		t.Errorf("podman: attach %v, want ByAPI", attach)
	}

	disconnected := onBridgeInspect("bridge", map[string]int{"lan": 1})
	delete(disconnected.NetworkSettings.Networks, "bridge")
	if _, _, attach := extractNetworkConfig(quietLogger(), disconnected, false); attach != PrimaryAttachByAPI {
		t.Errorf("bridge disconnected: attach %v, want ByAPI", attach)
	}

	gone := onBridgeInspect("gone", map[string]int{"lan": 1})
	if _, _, attach := extractNetworkConfig(quietLogger(), gone, false); attach != PrimaryAttachByAPI {
		t.Errorf("NetworkMode network disconnected: attach %v, want ByAPI", attach)
	}
}

func TestStaticIPMismatch(t *testing.T) {
	want := map[string]*network.EndpointIPAMConfig{
		"lan": {IPv4Address: "192.168.1.99"},
		"v6":  {IPv6Address: "fd00::99"},
	}
	ok := func() map[string]*network.EndpointSettings {
		return map[string]*network.EndpointSettings{
			"lan": {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: "192.168.1.99"}},
			"v6":  {IPAMConfig: &network.EndpointIPAMConfig{IPv6Address: "fd00::99"}},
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
		{"different IPv4", func(n map[string]*network.EndpointSettings) { n["lan"].IPAMConfig.IPv4Address = "192.168.1.2" }, "192.168.1.2"},
		{"IPv6 dropped", func(n map[string]*network.EndpointSettings) { n["v6"].IPAMConfig.IPv6Address = "" }, "fd00::99"},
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
func shortIDDuplicateInspect() *types.ContainerJSON {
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
		primary, additional, attach := extractNetworkConfig(quietLogger(), shortIDDuplicateInspect(), false)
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
