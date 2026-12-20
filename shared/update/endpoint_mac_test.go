package update

import (
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

const secondaryMAC = "02:42:dc:66:00:5a"

// macvlanSecondaryInspect: NetworkMode names a plain network and the static IP and MAC live on a
// second network.
func macvlanSecondaryInspect(networkMode string) *container.InspectResponse {
	return &container.InspectResponse{
		Name:       "/pihole",
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(networkMode)},
		Config:     &container.Config{Image: "pihole:2026.11"},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"backend": {
					NetworkID:  backendNetworkID,
					IPAddress:  netip.MustParseAddr("172.20.0.4"),
					MacAddress: mustMAC("ce:71:9f:48:36:9e"),
				},
				"macvlan": {
					NetworkID:  lanNetworkID,
					IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: netip.MustParseAddr("192.168.1.99")},
					IPAddress:  netip.MustParseAddr("192.168.1.99"),
					MacAddress: mustMAC(secondaryMAC),
				},
			},
		},
	}
}

func TestExtractNetworkConfig_SecondaryEndpointKeepsMAC(t *testing.T) {
	_, additional, _, _ := extractNetworkConfig(quietLogger(), macvlanSecondaryInspect("backend"))

	endpoint := additional["macvlan"]
	if endpoint == nil {
		t.Fatalf("macvlan not an additional network: %v", additional)
	}
	if endpoint.MacAddress.String() != secondaryMAC {
		t.Errorf("macvlan MAC = %q, want %q", endpoint.MacAddress, secondaryMAC)
	}
	if endpoint.IPAMConfig == nil || endpoint.IPAMConfig.IPv4Address != netip.MustParseAddr("192.168.1.99") {
		t.Errorf("macvlan static IP lost: %+v", endpoint.IPAMConfig)
	}
}

func TestExtractNetworkConfig_PlainSecondaryKeepsMAC(t *testing.T) {
	inspect := macvlanSecondaryInspect("backend")
	inspect.NetworkSettings.Networks["macvlan"].IPAMConfig = nil

	_, additional, _, _ := extractNetworkConfig(quietLogger(), inspect)

	if got := additional["macvlan"].MacAddress.String(); got != secondaryMAC {
		t.Errorf("macvlan MAC = %q, want %q", got, secondaryMAC)
	}
}

// The mode network's MAC is kept only when configured, which ExtractConfig learns from
// Config.MacAddress, not from the endpoint.
func TestExtractNetworkConfig_ModeNetworkRuntimeMACNotCopied(t *testing.T) {
	for _, mode := range []string{"macvlan", lanNetworkID} {
		t.Run(mode, func(t *testing.T) {
			primary, additional, _, _ := extractNetworkConfig(quietLogger(), macvlanSecondaryInspect(mode))

			if primary == nil || primary.EndpointsConfig["macvlan"] == nil {
				t.Fatalf("macvlan not sent at create: %+v", primary)
			}
			if mac := primary.EndpointsConfig["macvlan"].MacAddress; len(mac) != 0 {
				t.Errorf("mode network carries runtime MAC %s", mac)
			}
			if got := additional["backend"].MacAddress.String(); got != "ce:71:9f:48:36:9e" {
				t.Errorf("backend MAC = %q, want it kept", got)
			}
		})
	}
}

func TestExtractNetworkConfig_IPDerivedMACNotKeptForDynamicIP(t *testing.T) {
	inspect := macvlanSecondaryInspect("backend")
	inspect.NetworkSettings.Networks["macvlan"].IPAMConfig = nil
	inspect.NetworkSettings.Networks["macvlan"].MacAddress = mustMAC("02:42:c0:a8:01:63")

	_, additional, _, _ := extractNetworkConfig(quietLogger(), inspect)

	if mac := additional["macvlan"].MacAddress; len(mac) != 0 {
		t.Errorf("IP-derived MAC %s was kept", mac)
	}
}

// The static IP comes back with the replacement, so its derived MAC cannot clash with anyone.
func TestExtractNetworkConfig_IPDerivedMACKeptForStaticIP(t *testing.T) {
	inspect := macvlanSecondaryInspect("backend")
	inspect.NetworkSettings.Networks["macvlan"].MacAddress = mustMAC("02:42:c0:a8:01:63")

	_, additional, _, _ := extractNetworkConfig(quietLogger(), inspect)

	if got := additional["macvlan"].MacAddress.String(); got != "02:42:c0:a8:01:63" {
		t.Errorf("macvlan MAC = %q, want the MAC of the static IP kept", got)
	}
}

func TestExtractNetworkConfig_FallbackPrimaryKeepsMAC(t *testing.T) {
	inspect := macvlanSecondaryInspect("bridge")
	inspect.NetworkSettings.Networks["bridge"] = &network.EndpointSettings{NetworkID: bridgeNetworkID}

	primary, _, attach, _ := extractNetworkConfig(quietLogger(), inspect)

	if attach != PrimaryAttachByAPI || primary == nil || primary.EndpointsConfig["macvlan"] == nil {
		t.Fatalf("want macvlan as the fallback primary, got %+v (attach %v)", primary, attach)
	}
	if got := primary.EndpointsConfig["macvlan"].MacAddress.String(); got != secondaryMAC {
		t.Errorf("fallback MAC = %q, want %q", got, secondaryMAC)
	}
}

func TestDropEndpointMACs(t *testing.T) {
	ec := &ExtractedConfig{
		MacAddress:       mustMAC(configuredMAC),
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{"lan": {MacAddress: mustMAC(secondaryMAC)}}},
		AdditionalNets:   map[string]*network.EndpointSettings{"macvlan": {MacAddress: mustMAC(secondaryMAC)}},
	}

	ec.dropEndpointMACs()

	if len(ec.NetworkingConfig.EndpointsConfig["lan"].MacAddress) != 0 || len(ec.AdditionalNets["macvlan"].MacAddress) != 0 {
		t.Error("endpoint MACs not dropped")
	}
	if ec.MacAddress.String() != configuredMAC {
		t.Error("configured top-level MAC must stay for the legacy create")
	}
}
