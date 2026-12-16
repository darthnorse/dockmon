package compose

import (
	"fmt"
	"net"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/network"
)

// serviceMACs maps each service with a service-level mac_address to it. Below API 1.44 compose v2
// sent that MAC even when network_mode left no endpoint to carry it; compose v5 drops it.
func serviceMACs(project *types.Project) (map[string]network.HardwareAddr, error) {
	if project == nil {
		return nil, nil
	}
	macs := map[string]network.HardwareAddr{}
	for name, svc := range project.Services {
		if svc.MacAddress == "" {
			continue
		}
		mac, err := net.ParseMAC(svc.MacAddress)
		if err != nil {
			return nil, fmt.Errorf("service %s: invalid mac_address: %w", name, err)
		}
		macs[name] = network.HardwareAddr(mac)
	}
	return macs, nil
}
