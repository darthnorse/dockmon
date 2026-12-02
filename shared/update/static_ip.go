package update

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/docker/docker/api/types/network"
)

func addStaticIP(into map[string]*network.EndpointIPAMConfig, networkName string, endpoint *network.EndpointSettings) {
	if endpoint != nil && endpoint.IPAMConfig != nil {
		into[networkName] = endpoint.IPAMConfig
	}
}

// staticIPMismatch reports every network whose attached endpoint does not carry the requested
// static addresses. Docker can accept an endpoint request and still drop its IPAM config.
func staticIPMismatch(want map[string]*network.EndpointIPAMConfig, got map[string]*network.EndpointSettings) error {
	var problems []string
	for name, ipam := range want {
		endpoint := got[name]
		if endpoint == nil {
			problems = append(problems, fmt.Sprintf("%s: not attached", name))
			continue
		}
		var have network.EndpointIPAMConfig
		if endpoint.IPAMConfig != nil {
			have = *endpoint.IPAMConfig
		}
		if ipam.IPv4Address != "" && have.IPv4Address != ipam.IPv4Address {
			problems = append(problems, fmt.Sprintf("%s: want IPv4 %s, got %q", name, ipam.IPv4Address, have.IPv4Address))
		}
		if ipam.IPv6Address != "" && have.IPv6Address != ipam.IPv6Address {
			problems = append(problems, fmt.Sprintf("%s: want IPv6 %s, got %q", name, ipam.IPv6Address, have.IPv6Address))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("static IP not preserved (%s)", strings.Join(problems, "; "))
}

func (u *Updater) verifyStaticIPs(ctx context.Context, containerID string, want map[string]*network.EndpointIPAMConfig) error {
	if len(want) == 0 {
		return nil
	}
	inspect, err := u.cli.ContainerInspect(ctx, containerID)
	if err != nil {
		return fmt.Errorf("failed to inspect new container: %w", err)
	}
	var attached map[string]*network.EndpointSettings
	if inspect.NetworkSettings != nil {
		attached = inspect.NetworkSettings.Networks
	}
	return staticIPMismatch(want, attached)
}
