package update

import (
	"net"
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

const configuredMAC = "02:42:dc:00:00:5a"

func extractedWithMAC(mode, mac string, primary *network.NetworkingConfig, attach PrimaryAttach) *ExtractedConfig {
	return &ExtractedConfig{
		Config:           &container.Config{},
		MacAddress:       mustMAC(mac),
		HostConfig:       &container.HostConfig{NetworkMode: container.NetworkMode(mode)},
		NetworkingConfig: primary,
		PrimaryAttach:    attach,
	}
}

func endpointMAC(cfg *network.NetworkingConfig, name string) (string, bool) {
	if cfg == nil || cfg.EndpointsConfig[name] == nil {
		return "", false
	}
	return cfg.EndpointsConfig[name].MacAddress.String(), true
}

func mustMAC(s string) network.HardwareAddr {
	if s == "" {
		return nil
	}
	mac, err := net.ParseMAC(s)
	if err != nil {
		panic(err)
	}
	return network.HardwareAddr(mac)
}

func TestCreateNetworkingConfig_MACOnPrimaryEndpointFromAPI144(t *testing.T) {
	primary := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
		"lan": {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("172.30.0.10")}},
	}}
	ec := extractedWithMAC("lan", configuredMAC, primary, PrimaryAttachAtCreate)

	got := createNetworkingConfig(ec, true, "1.51")

	if mac, _ := endpointMAC(got, "lan"); mac != configuredMAC {
		t.Errorf("lan endpoint MAC = %q, want %q", mac, configuredMAC)
	}
	if got.EndpointsConfig["lan"].IPAMConfig.IPv4Address != netip.MustParseAddr("172.30.0.10") {
		t.Error("static IP lost from the primary endpoint")
	}
	if len(primary.EndpointsConfig["lan"].MacAddress) != 0 {
		t.Error("extracted NetworkingConfig was mutated")
	}
}

func TestCreateNetworkingConfig_MACOnModeNetworkWithoutStaticConfig(t *testing.T) {
	for _, mode := range []string{"bridge", "lan", "8f2c3d4e5a6b"} {
		t.Run(mode, func(t *testing.T) {
			got := createNetworkingConfig(extractedWithMAC(mode, configuredMAC, nil, PrimaryAttachByAPI), false, "1.51")
			if mac, _ := endpointMAC(got, mode); mac != configuredMAC {
				t.Errorf("%s endpoint MAC = %q, want %q", mode, mac, configuredMAC)
			}
		})
	}
}

func TestCreateNetworkingConfig_MACOnBridgeKeepsOtherCreateEndpoint(t *testing.T) {
	primary := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
		"lan": {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("172.30.0.10")}},
	}}

	got := createNetworkingConfig(extractedWithMAC("bridge", configuredMAC, primary, PrimaryAttachByAPI), true, "1.51")

	if mac, _ := endpointMAC(got, "bridge"); mac != configuredMAC {
		t.Errorf("bridge endpoint MAC = %q, want %q", mac, configuredMAC)
	}
	if mac, ok := endpointMAC(got, "lan"); !ok || mac != "" {
		t.Errorf("lan endpoint = (%q, %v), want it sent without a MAC", mac, ok)
	}
}

func TestCreateNetworkingConfig_PrimaryConnectedAfterCreateIsNotSent(t *testing.T) {
	primary := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
		"lan": {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("172.30.0.10")}},
	}}

	got := createNetworkingConfig(extractedWithMAC("bridge", configuredMAC, primary, PrimaryAttachAfterCreate), false, "1.51")

	if _, ok := endpointMAC(got, "lan"); ok {
		t.Error("lan is connected after create and must not be sent at create")
	}
	if mac, _ := endpointMAC(got, "bridge"); mac != configuredMAC {
		t.Errorf("bridge endpoint MAC = %q, want %q", mac, configuredMAC)
	}
}

func TestCreateNetworkingConfig_UnchangedWithoutMACOrBelowAPI144(t *testing.T) {
	primary := &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
		"lan": {Aliases: []string{"web"}},
	}}
	cases := []struct {
		name, mode, mac, api string
		atCreate             bool
	}{
		{"no MAC", "lan", "", "1.51", true},
		{"legacy API sends Config.MacAddress", "lan", configuredMAC, "1.43", true},
		{"host", "host", configuredMAC, "1.51", false},
		{"none", "none", configuredMAC, "1.51", false},
		{"container mode", "container:db", configuredMAC, "1.51", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var want *network.NetworkingConfig
			if tc.atCreate {
				want = primary
			}
			got := createNetworkingConfig(extractedWithMAC(tc.mode, tc.mac, primary, PrimaryAttachAtCreate), tc.atCreate, tc.api)
			if got != want {
				t.Errorf("got %#v, want the extracted config untouched (%#v)", got, want)
			}
		})
	}
}
