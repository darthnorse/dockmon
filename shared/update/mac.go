package update

import (
	"context"
	"encoding/json"
	"fmt"

	sharedDocker "github.com/darthnorse/dockmon-shared/docker"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
)

// lastAPIWithConfigMAC is the last API version whose inspect reports Config.MacAddress. Only a
// configured MAC is reported there; the endpoint MAC is the runtime one either way.
const lastAPIWithConfigMAC = "1.51"

// readConfiguredMAC returns the MAC the container was created with, or nil when Docker assigned it.
// Above API 1.51 inspect no longer says, so the container is inspected again at 1.51.
func readConfiguredMAC(ctx context.Context, cli *client.Client, inspect client.ContainerInspectResult) (network.HardwareAddr, error) {
	raw := inspect.Raw
	if versions.GreaterThan(cli.ClientVersion(), lastAPIWithConfigMAC) {
		pinned, err := sharedDocker.PinnedClient(cli, lastAPIWithConfigMAC, nil)
		if err != nil {
			return nil, err
		}
		defer pinned.Close()
		result, err := pinned.ContainerInspect(ctx, inspect.Container.ID, client.ContainerInspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("inspect at API %s: %w", lastAPIWithConfigMAC, err)
		}
		raw = result.Raw
	}
	var body struct {
		Config struct {
			MacAddress network.HardwareAddr
		}
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("decode inspect: %w", err)
	}
	return body.Config.MacAddress, nil
}
