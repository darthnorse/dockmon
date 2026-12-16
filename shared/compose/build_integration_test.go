//go:build integration

package compose

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"

	sharedDocker "github.com/darthnorse/dockmon-shared/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

const (
	buildTestRegistryPort = "5099"
	buildTestUser         = "dockmon"
	buildTestPassword     = "build-secret"
)

// startAuthRegistry runs registry:2 with htpasswd auth on the daemon under test and pushes
// alpine:3.18 to it as base:1. The registry is localhost from the daemon's side, so no TLS.
func startAuthRegistry(t *testing.T, ctx context.Context, cli *client.Client) string {
	t.Helper()
	for _, ref := range []string{"registry:2", "alpine:3.18"} {
		pull, err := cli.ImagePull(ctx, ref, client.ImagePullOptions{})
		require.NoError(t, err)
		require.NoError(t, pull.Wait(ctx), "pull %s", ref)
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(buildTestPassword), bcrypt.DefaultCost)
	require.NoError(t, err)
	htpasswd := []byte(buildTestUser + ":" + string(hash) + "\n")

	port := network.MustParsePort("5000/tcp")
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image: "registry:2",
			Env: []string{
				"REGISTRY_AUTH=htpasswd",
				"REGISTRY_AUTH_HTPASSWD_REALM=test",
				"REGISTRY_AUTH_HTPASSWD_PATH=/auth/htpasswd",
			},
			ExposedPorts: network.PortSet{port: {}},
		},
		HostConfig: &container.HostConfig{
			PortBindings: network.PortMap{port: {{HostPort: buildTestRegistryPort}}},
		},
		Name: fmt.Sprintf("dockmon-build-registry-%d", time.Now().UnixNano()),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.Background(), created.ID, client.ContainerRemoveOptions{Force: true})
	})

	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "auth/", Typeflag: tar.TypeDir, Mode: 0o755}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "auth/htpasswd", Mode: 0o644, Size: int64(len(htpasswd))}))
	_, err = tw.Write(htpasswd)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	_, err = cli.CopyToContainer(ctx, created.ID, client.CopyToContainerOptions{DestinationPath: "/", Content: &archive})
	require.NoError(t, err)
	_, err = cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{})
	require.NoError(t, err)

	registryHost := "localhost:" + buildTestRegistryPort
	base := registryHost + "/base:1"
	_, err = cli.ImageTag(ctx, client.ImageTagOptions{Source: "alpine:3.18", Target: base})
	require.NoError(t, err)
	authJSON, err := json.Marshal(registry.AuthConfig{Username: buildTestUser, Password: buildTestPassword, ServerAddress: registryHost})
	require.NoError(t, err)

	deadline := time.Now().Add(30 * time.Second)
	for {
		push, err := cli.ImagePush(ctx, base, client.ImagePushOptions{RegistryAuth: base64.URLEncoding.EncodeToString(authJSON)})
		if err == nil {
			err = push.Wait(ctx)
		}
		if err == nil {
			break
		}
		require.True(t, time.Now().Before(deadline), "push base image: %v", err)
		time.Sleep(time.Second)
	}
	_, err = cli.ImageRemove(ctx, base, client.ImageRemoveOptions{})
	require.NoError(t, err)
	return registryHost
}

func TestIntegration_BuildUsesBuildKitAndDeployCredentials(t *testing.T) {
	ctx := context.Background()
	cli, err := sharedDocker.CreateLocalClient()
	require.NoError(t, err)
	defer cli.Close()
	require.NoError(t, sharedDocker.NegotiateAPIVersion(ctx, cli), "daemon preflight")
	t.Logf("negotiated API %s", cli.ClientVersion())

	registryHost := startAuthRegistry(t, ctx, cli)
	project := fmt.Sprintf("dockmon-build-%d", time.Now().UnixNano())
	req := DeployRequest{
		DeploymentID: project,
		ProjectName:  project,
		Action:       "up",
		StacksDir:    t.TempDir(),
		ComposeYAML: `services:
  app:
    build:
      context: .
      dockerfile_inline: |
        FROM ` + registryHost + `/base:1
        RUN --mount=type=cache,target=/cache echo built-with-buildkit > /built
    command: ["sh", "-c", "cat /built && sleep 600"]
`,
		RegistryCredentials: []RegistryCredential{{RegistryURL: registryHost, Username: buildTestUser, Password: buildTestPassword}},
	}
	log := logrus.New()
	log.SetOutput(io.Discard)
	svc := NewService(cli, log)
	t.Cleanup(func() {
		down := req
		down.RemoveVolumes = true
		svc.Teardown(context.Background(), down)
		_, _ = cli.ImageRemove(context.Background(), project+"-app", client.ImageRemoveOptions{Force: true})
	})

	result := svc.Deploy(ctx, req)
	require.True(t, result.Success, "deploy: %+v", result.Error)

	deployed := result.Services["app"]
	logs, err := cli.ContainerLogs(ctx, deployed.ContainerID, client.ContainerLogsOptions{ShowStdout: true})
	require.NoError(t, err)
	defer logs.Close()
	out, _ := io.ReadAll(logs)
	require.Contains(t, string(out), "built-with-buildkit")
}

// docker compose tolerates a failed pull of an image the project builds.
func TestIntegration_PullSkipsFailuresForImagesTheProjectBuilds(t *testing.T) {
	ctx := context.Background()
	cli, err := sharedDocker.CreateLocalClient()
	require.NoError(t, err)
	defer cli.Close()
	require.NoError(t, sharedDocker.NegotiateAPIVersion(ctx, cli), "daemon preflight")

	project := fmt.Sprintf("dockmon-buildpull-%d", time.Now().UnixNano())
	image := project + "-local:1"
	req := DeployRequest{
		DeploymentID: project,
		ProjectName:  project,
		Action:       "up",
		StacksDir:    t.TempDir(),
		PullImages:   true,
		ComposeYAML: `services:
  app:
    image: ` + image + `
    build:
      context: .
      dockerfile_inline: |
        FROM alpine:3.18
        RUN echo built > /built
    command: ["sleep", "600"]
  sidecar:
    image: ` + image + `
    command: ["sleep", "600"]
`,
	}
	log := logrus.New()
	log.SetOutput(io.Discard)
	svc := NewService(cli, log)
	t.Cleanup(func() {
		down := req
		down.RemoveVolumes = true
		svc.Teardown(context.Background(), down)
		_, _ = cli.ImageRemove(context.Background(), image, client.ImageRemoveOptions{Force: true})
	})

	result := svc.Deploy(ctx, req)
	require.True(t, result.Success, "deploy: %+v", result.Error)
	assert.Len(t, result.Services, 2)
}
