//go:build integration

package compose

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	sharedDocker "github.com/darthnorse/dockmon-shared/docker"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Below API 1.44 the daemon reads only the top-level MacAddress, which compose v5 no longer sends.
func TestIntegration_DeployKeepsConfiguredMACAddresses(t *testing.T) {
	ctx := context.Background()
	cli, err := sharedDocker.CreateLocalClient()
	require.NoError(t, err)
	defer cli.Close()
	require.NoError(t, sharedDocker.NegotiateAPIVersion(ctx, cli), "daemon preflight")
	t.Logf("negotiated API %s", cli.ClientVersion())

	const serviceMAC, endpointMAC, modeMAC = "02:42:ac:1f:00:42", "02:42:ac:1f:00:43", "02:42:ac:1f:00:44"
	project := fmt.Sprintf("dockmon-mac-%d", time.Now().UnixNano())
	req := DeployRequest{
		DeploymentID: project,
		ProjectName:  project,
		Action:       "up",
		StacksDir:    t.TempDir(),
		ComposeYAML: `services:
  service-level:
    image: alpine:3.18
    command: ["sleep", "600"]
    mac_address: ` + serviceMAC + `
  endpoint-level:
    image: alpine:3.18
    command: ["sleep", "600"]
    networks:
      default:
        mac_address: ` + endpointMAC + `
  network-mode:
    image: alpine:3.18
    command: ["sleep", "600"]
    network_mode: bridge
    mac_address: ` + modeMAC + `
`,
	}
	log := logrus.New()
	log.SetOutput(io.Discard)
	svc := NewService(cli, log)
	t.Cleanup(func() {
		down := req
		down.RemoveVolumes = true
		svc.Teardown(context.Background(), down)
	})

	result := svc.Deploy(ctx, req)
	require.True(t, result.Success, "deploy: %+v", result.Error)

	want := map[string][2]string{
		"service-level":  {serviceMAC, project + "_default"},
		"endpoint-level": {endpointMAC, project + "_default"},
	}
	// From API 1.44 docker compose itself drops mac_address when network_mode is set.
	if versions.LessThan(cli.ClientVersion(), sharedDocker.FirstAPIWithEndpointMAC) {
		want["network-mode"] = [2]string{modeMAC, "bridge"}
	}
	for service, want := range want {
		deployed, ok := result.Services[service]
		require.True(t, ok, "service %s missing from %v", service, result.Services)
		inspect, err := cli.ContainerInspect(ctx, deployed.ContainerID, client.ContainerInspectOptions{})
		require.NoError(t, err)
		endpoint := inspect.Container.NetworkSettings.Networks[want[1]]
		require.NotNil(t, endpoint, "%s networks: %v", service, inspect.Container.NetworkSettings.Networks)
		assert.Equal(t, want[0], endpoint.MacAddress.String(), service)
	}
}
