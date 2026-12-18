package update

import (
	"context"
	"fmt"
	"strings"

	sharedDocker "github.com/darthnorse/dockmon-shared/docker"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	"github.com/sirupsen/logrus"
)

// DetectOptions detects runtime options (Podman, API version) from Docker daemon.
// Returns options that can be passed to NewUpdater.
func DetectOptions(ctx context.Context, cli *client.Client, log *logrus.Logger) UpdaterOptions {
	options := UpdaterOptions{}

	// Detect Podman
	isPodman, err := detectPodman(ctx, cli)
	if err != nil {
		log.WithError(err).Warn("Failed to detect Podman, assuming Docker")
	}
	options.IsPodman = isPodman

	if isPodman {
		log.Info("Detected Podman runtime - will apply compatibility fixes")
	}

	if err := sharedDocker.NegotiateAPIVersion(ctx, cli); err != nil {
		log.WithError(err).Warn("Failed to negotiate the Docker API version, assuming legacy mode")
	} else {
		options.SupportsNetworkingConfig = versions.GreaterThanOrEqualTo(cli.ClientVersion(), "1.44")
	}
	if options.SupportsNetworkingConfig {
		log.Infof("Docker API %s supports networking_config at creation", cli.ClientVersion())
	} else {
		log.Infof("Docker API %s requires manual network connection (legacy mode)", cli.ClientVersion())
	}

	return options
}

// detectPodman returns true if connected to Podman instead of Docker.
func detectPodman(ctx context.Context, cli *client.Client) (bool, error) {
	infoResult, err := cli.Info(ctx, client.InfoOptions{})
	info := infoResult.Info
	if err != nil {
		return false, fmt.Errorf("failed to get Docker info: %w", err)
	}

	// Check multiple indicators for reliability:
	// 1. Operating system contains "podman"
	osLower := strings.ToLower(info.OperatingSystem)
	if strings.Contains(osLower, "podman") {
		return true, nil
	}

	// 2. Server version components contain "podman"
	version, err := cli.ServerVersion(ctx, client.ServerVersionOptions{})
	if err == nil {
		for _, comp := range version.Components {
			if strings.ToLower(comp.Name) == "podman" {
				return true, nil
			}
		}
	}

	return false, nil
}
