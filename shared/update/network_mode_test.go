package update

import (
	"context"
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
	cases := []struct {
		name        string
		networkMode string
		want        string
	}{
		{"by name", "lan", "lan"},
		{"by full network ID", lanNetworkID, "lan"},
		{"default bridge", "bridge", ""},
		{"default", "default", ""},
		{"empty", "", ""},
		{"network the container was disconnected from", "gone", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := networkModeNetwork(tc.networkMode, twoStaticNetworksInspect(tc.networkMode).NetworkSettings.Networks)
			if got != tc.want {
				t.Errorf("networkModeNetwork(%q) = %q, want %q", tc.networkMode, got, tc.want)
			}
		})
	}
}

func TestExtractNetworkConfig_NetworkModeByIDPicksThatNetwork(t *testing.T) {
	// Map iteration order is random; repeat so a lucky fallback pick cannot pass.
	for i := 0; i < 50; i++ {
		primary, additional, _ := extractNetworkConfig(quietLogger(), twoStaticNetworksInspect(lanNetworkID))
		if primary == nil || primary.EndpointsConfig["lan"] == nil {
			t.Fatalf("iteration %d: primary = %+v, want lan", i, primary)
		}
		if additional["backend"] == nil || additional["lan"] != nil {
			t.Fatalf("iteration %d: additional = %+v, want only backend", i, additional)
		}
	}
}

func TestExtractConfig_PrimaryIsNetworkMode(t *testing.T) {
	cases := []struct {
		name        string
		networkMode string
		want        bool
	}{
		{"mode names the primary", "lan", true},
		{"mode is the primary's ID", lanNetworkID, true},
		{"bridge mode, primary chosen by fallback", "bridge", false},
		{"mode network disconnected", "gone", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			extracted, err := ExtractConfig(context.Background(), nil, quietLogger(),
				twoStaticNetworksInspect(tc.networkMode), "traefik:v3.8", nil, nil, nil, false)
			if err != nil {
				t.Fatalf("ExtractConfig: %v", err)
			}
			if extracted.PrimaryIsNetworkMode != tc.want {
				t.Errorf("PrimaryIsNetworkMode = %v, want %v", extracted.PrimaryIsNetworkMode, tc.want)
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
	if extracted.NetworkingConfig != nil || extracted.PrimaryIsNetworkMode {
		t.Errorf("expected no create-time endpoint, got %+v (flag %v)", extracted.NetworkingConfig, extracted.PrimaryIsNetworkMode)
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
	return &types.ContainerJSON{
		ContainerJSONBase: &types.ContainerJSONBase{
			Name:       "/traefik",
			HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(shortID)},
		},
		Config: &container.Config{Image: "traefik:v3.7"},
		NetworkSettings: &types.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				shortID: {
					NetworkID:  lanNetworkID,
					IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: "192.168.1.99"},
				},
				"lan": {
					NetworkID:  lanNetworkID,
					IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: "192.168.1.99"},
				},
			},
		},
	}
}

func TestNetworkModeNetwork_MatchesShortNetworkID(t *testing.T) {
	networks := map[string]*network.EndpointSettings{
		"lan":     {NetworkID: lanNetworkID},
		"backend": {NetworkID: backendNetworkID},
	}
	if got := networkModeNetwork(lanNetworkID[:12], networks); got != "lan" {
		t.Errorf("short ID: got %q, want lan", got)
	}
	if got := networkModeNetwork("", networks); got != "" {
		t.Errorf("empty mode: got %q, want \"\"", got)
	}
}

func TestExtractNetworkConfig_DuplicateEntriesForOneNetworkCollapse(t *testing.T) {
	for i := 0; i < 50; i++ {
		primary, additional, primaryIsNetworkMode := extractNetworkConfig(quietLogger(), shortIDDuplicateInspect())
		if primary == nil || len(primary.EndpointsConfig) != 1 || primary.EndpointsConfig["lan"] == nil {
			t.Fatalf("iteration %d: primary = %+v, want only lan", i, primary)
		}
		if len(additional) != 0 {
			t.Fatalf("iteration %d: additional = %+v, want none", i, additional)
		}
		if !primaryIsNetworkMode {
			t.Fatalf("iteration %d: primary should be the NetworkMode network", i)
		}
	}
}
