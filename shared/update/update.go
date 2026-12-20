package update

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	sharedDocker "github.com/darthnorse/dockmon-shared/docker"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	"github.com/sirupsen/logrus"
)

// Updater performs container updates using the shared update logic.
type Updater struct {
	cli     *client.Client
	log     *logrus.Logger
	options UpdaterOptions
}

// NewUpdater creates a new Updater with the given options.
func NewUpdater(cli *client.Client, log *logrus.Logger, options UpdaterOptions) *Updater {
	return &Updater{
		cli:     cli,
		log:     log,
		options: options,
	}
}

// Update performs a rolling update of a container.
// Returns the update result with old/new container IDs.
func (u *Updater) Update(ctx context.Context, req UpdateRequest) *UpdateResult {
	containerID := req.ContainerID
	newImage := req.NewImage

	u.log.WithFields(logrus.Fields{
		"container_id": truncateID(containerID),
		"new_image":    newImage,
	}).Info("Starting container update")

	// Default timeouts
	if req.StopTimeout == 0 {
		req.StopTimeout = 30
	}
	if req.HealthTimeout == 0 {
		req.HealthTimeout = 120
	}

	if err := sharedDocker.NegotiateAPIVersion(ctx, u.cli); err != nil {
		return u.failResult(containerID, err)
	}

	// Step 1: Pull new image with layer progress
	u.sendProgress(StagePulling, fmt.Sprintf("Pulling image %s", newImage))

	if err := u.pullImageWithProgress(ctx, req); err != nil {
		return u.failResult(containerID, err)
	}

	// Step 2: Inspect container to get configuration
	u.sendProgress(StageConfiguring, "Reading container configuration")
	oldContainerResult, err := u.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	oldContainer := oldContainerResult.Container
	if err != nil {
		return u.failResult(containerID, fmt.Errorf("failed to inspect container: %w", err))
	}

	// Capture original running state to restore after update
	// See: https://github.com/darthnorse/dockmon/issues/90
	wasRunning := oldContainer.State.Running

	// Step 3: Get image labels and env for filtering.
	// Use oldContainer.Image (immutable image ID set at container-create time)
	// rather than a tag, since the earlier ImagePull may have retargeted the tag.
	// On error, the returned value is nil and the filter helpers degrade to
	// "no defaults to subtract" - the new container keeps all inherited values.
	oldImageLabels, err := GetImageLabels(ctx, u.cli, oldContainer.Image)
	if err != nil {
		u.log.WithError(err).Warn("Failed to get old image labels, continuing without label filtering")
	}

	newImageLabels, err := GetImageLabels(ctx, u.cli, newImage)
	if err != nil {
		u.log.WithError(err).Warn("Failed to get new image labels, continuing without label filtering")
	}

	oldImageEnv, err := GetImageEnv(ctx, u.cli, oldContainer.Image)
	if err != nil {
		u.log.WithError(err).Warn("Failed to get old image env, continuing without env filtering")
	}

	// Step 4: Find dependent containers BEFORE we stop the parent
	containerName := strings.TrimPrefix(oldContainer.Name, "/")
	dependentContainers, err := FindDependentContainers(ctx, u.cli, u.log, &oldContainer, containerName, containerID)
	if err != nil {
		u.log.WithError(err).Warn("Failed to find dependent containers, continuing")
	}
	if len(dependentContainers) > 0 {
		u.log.Infof("Found %d dependent container(s) using network_mode: container:%s",
			len(dependentContainers), containerName)
	}

	// Step 5: Extract and transform config using struct copy
	mac, err := readConfiguredMAC(ctx, u.cli, oldContainerResult)
	if err != nil {
		return u.failResult(containerID, fmt.Errorf("read the configured MAC address: %w", err))
	}
	extractedConfig, err := ExtractConfig(ctx, u.cli, u.log, &oldContainer, mac, newImage, oldImageLabels, newImageLabels, oldImageEnv, u.options.IsPodman)
	if err != nil {
		return u.failResult(containerID, err)
	}
	if u.options.SupportsNetworkingConfig && !u.options.IsPodman && extractedConfig.ModeNetwork != "" {
		extractedConfig.sendAllAtCreate()
	} else {
		extractedConfig.dropEndpointMACs()
	}

	// Step 6: Create backup (stop + rename)
	u.sendProgress(StageBackup, "Stopping container and creating backup")
	backupName, err := CreateBackup(ctx, u.cli, u.log, containerID, containerName, req.StopTimeout)
	if err != nil {
		return u.recoverFromBackupFailure(ctx, containerID, containerName, err, wasRunning, dependentContainers, req.StopTimeout)
	}

	// Step 7: Create new container with original name
	u.sendProgress(StageCreating, "Creating new container")

	primaryAtCreate := extractedConfig.PrimaryAttach == PrimaryAttachAtCreate ||
		(extractedConfig.PrimaryAttach == PrimaryAttachByAPI && u.options.SupportsNetworkingConfig)

	createOpts := client.ContainerCreateOptions{
		Config:           extractedConfig.Config,
		HostConfig:       extractedConfig.HostConfig,
		NetworkingConfig: createNetworkingConfig(extractedConfig, primaryAtCreate, u.cli.ClientVersion()),
		Name:             containerName,
	}
	var newContainerResp client.ContainerCreateResult
	if len(extractedConfig.MacAddress) > 0 && versions.LessThan(u.cli.ClientVersion(), sharedDocker.FirstAPIWithEndpointMAC) {
		newContainerResp, err = u.createWithLegacyMAC(ctx, createOpts, extractedConfig.MacAddress)
	} else {
		newContainerResp, err = u.cli.ContainerCreate(ctx, createOpts)
	}
	if err != nil {
		return u.rollback(ctx, containerID, fmt.Errorf("failed to create container: %w", err), backupName, containerName, wasRunning, dependentContainers, req.StopTimeout)
	}
	newContainerID := newContainerResp.ID

	u.log.Infof("Created new container %s", truncateID(newContainerID))

	staticIPs := map[string]*network.EndpointIPAMConfig{}
	if extractedConfig.NetworkingConfig != nil {
		for networkName, endpointConfig := range extractedConfig.NetworkingConfig.EndpointsConfig {
			if !primaryAtCreate {
				u.log.Debugf("Connecting primary network post-creation: %s", networkName)
				if _, err := u.cli.NetworkConnect(ctx, networkName, client.NetworkConnectOptions{Container: newContainerID, EndpointConfig: endpointConfig}); err != nil {
					u.log.WithError(err).Errorf("Failed to connect primary network %s", networkName)
					u.cli.ContainerRemove(ctx, newContainerID, client.ContainerRemoveOptions{Force: true})
					return u.rollback(ctx, containerID, fmt.Errorf("failed to connect primary network: %w", err), backupName, containerName, wasRunning, dependentContainers, req.StopTimeout)
				}
			}
			addStaticIP(staticIPs, networkName, endpointConfig)
		}
	}

	for networkName, endpointConfig := range extractedConfig.AdditionalNets {
		u.log.Debugf("Connecting to additional network: %s", networkName)
		if _, err := u.cli.NetworkConnect(ctx, networkName, client.NetworkConnectOptions{Container: newContainerID, EndpointConfig: endpointConfig}); err != nil {
			u.log.WithError(err).Warnf("Failed to connect to network %s (continuing)", networkName)
			continue
		}
		addStaticIP(staticIPs, networkName, endpointConfig)
	}

	if err := u.verifyStaticIPs(ctx, newContainerID, staticIPs); err != nil {
		u.log.WithError(err).Error("New container lost its static network config, rolling back")
		u.cli.ContainerRemove(ctx, newContainerID, client.ContainerRemoveOptions{Force: true})
		return u.rollback(ctx, containerID, err, backupName, containerName, wasRunning, dependentContainers, req.StopTimeout)
	}

	// Step 8: Start new container
	u.sendProgress(StageStarting, "Starting new container")
	if _, err := u.cli.ContainerStart(ctx, newContainerID, client.ContainerStartOptions{}); err != nil {
		u.cli.ContainerRemove(ctx, newContainerID, client.ContainerRemoveOptions{Force: true})
		return u.rollback(ctx, containerID, fmt.Errorf("failed to start container: %w", err), backupName, containerName, wasRunning, dependentContainers, req.StopTimeout)
	}

	// Step 9: Health check
	u.sendProgress(StageHealthCheck, "Waiting for container to be healthy")
	if err := WaitForHealthy(ctx, u.cli, u.log, newContainerID, req.HealthTimeout); err != nil {
		u.log.WithError(err).Warn("Health check failed, rolling back")
		stopTimeout := req.StopTimeout
		u.cli.ContainerStop(ctx, newContainerID, client.ContainerStopOptions{Timeout: &stopTimeout})
		u.cli.ContainerRemove(ctx, newContainerID, client.ContainerRemoveOptions{Force: true})
		return u.rollback(ctx, containerID, fmt.Errorf("health check failed: %w", err), backupName, containerName, wasRunning, dependentContainers, req.StopTimeout)
	}

	// Step 10: Restore original stopped state if container wasn't running before update
	// This ensures stopped containers remain stopped after update (Issue #90)
	if !wasRunning {
		u.log.Info("Container was stopped before update, restoring stopped state")
		stopTimeout := req.StopTimeout
		if _, err := u.cli.ContainerStop(ctx, newContainerID, client.ContainerStopOptions{Timeout: &stopTimeout}); err != nil {
			u.log.WithError(err).Warn("Failed to stop container after update (was originally stopped)")
			// Continue anyway - update succeeded, just state restoration failed
		}
	}

	// Step 11: Recreate dependent containers with new parent ID
	var failedDeps []string
	if len(dependentContainers) > 0 {
		u.sendProgress(StageDependents,
			fmt.Sprintf("Recreating %d dependent container(s)", len(dependentContainers)))

		failedDeps = RecreateDependentContainers(ctx, u.cli, u.log, dependentContainers, newContainerID, u.isRunning(ctx, newContainerID, wasRunning), req.StopTimeout, u.options.IsPodman)
		if len(failedDeps) > 0 {
			u.log.Warnf("Failed to recreate dependent containers: %v", failedDeps)
			// Note: We continue despite failures - main container update succeeded
		}
	}

	// Step 12: Cleanup backup (success path)
	u.sendProgress(StageCleanup, "Removing backup container")
	RemoveBackup(ctx, u.cli, u.log, backupName)

	// Success!
	result := &UpdateResult{
		Success:          true,
		OldContainerID:   truncateID(containerID),
		NewContainerID:   truncateID(newContainerID),
		ContainerName:    containerName,
		FailedDependents: failedDeps,
	}

	u.sendProgress(StageCompleted, fmt.Sprintf("Update complete, new container: %s", truncateID(newContainerID)))

	u.log.WithFields(logrus.Fields{
		"old_container": truncateID(containerID),
		"new_container": truncateID(newContainerID),
		"name":          containerName,
	}).Info("Container update completed successfully")

	return result
}

// pullImageWithProgress pulls a Docker image with layer progress reporting.
func (u *Updater) pullImageWithProgress(ctx context.Context, req UpdateRequest) error {
	pullOpts := client.ImagePullOptions{}
	if req.RegistryAuth != nil && req.RegistryAuth.Username != "" {
		authConfig := registry.AuthConfig{
			Username: req.RegistryAuth.Username,
			Password: req.RegistryAuth.Password,
		}
		encodedJSON, err := json.Marshal(authConfig)
		if err == nil {
			pullOpts.RegistryAuth = base64.URLEncoding.EncodeToString(encodedJSON)
			u.log.WithField("username", req.RegistryAuth.Username).Info("Using registry authentication for image pull")
		} else {
			u.log.WithError(err).Error("Failed to encode registry auth")
		}
	} else {
		u.log.Debug("No registry authentication provided for image pull")
	}

	reader, err := u.cli.ImagePull(ctx, req.NewImage, pullOpts)
	if err != nil {
		return fmt.Errorf("failed to pull image: %w", err)
	}
	defer reader.Close()

	// Track layer progress state for aggregation
	layerStatus := make(map[string]*LayerProgress)
	var lastBroadcast time.Time
	var lastPercent int

	// Speed calculation state
	lastSpeedCheck := time.Now()
	var lastTotalBytes int64
	var speedSamples []float64
	var currentSpeedMbps float64

	// Parse JSON lines from the progress stream
	scanner := bufio.NewScanner(reader)
	buf := make([]byte, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var msg jsonstream.Message
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}

		// Docker reports pull failures as in-band error lines over HTTP 200.
		if msg.Error != nil {
			return fmt.Errorf("pull error for %s: %s", req.NewImage, msg.Error.Message)
		}

		if msg.ID == "" {
			continue
		}

		layer, exists := layerStatus[msg.ID]
		if !exists {
			layer = &LayerProgress{}
			layerStatus[msg.ID] = layer
		}

		layer.ID = msg.ID
		layer.Status = msg.Status

		// Handle completion events specially
		if msg.Status == "Pull complete" || msg.Status == "Already exists" {
			layer.Current = layer.Total
		} else if msg.Progress != nil {
			layer.Current = msg.Progress.Current
			if msg.Progress.Total > 0 {
				layer.Total = msg.Progress.Total
			}
		} else {
			layer.Current = 0
		}

		// Calculate percent for this layer
		if layer.Total > 0 {
			layer.Percent = int((layer.Current * 100) / layer.Total)
		}

		// Calculate overall progress
		var totalBytes, downloadedBytes int64
		for _, l := range layerStatus {
			if l.Total > 0 {
				totalBytes += l.Total
				downloadedBytes += l.Current
			}
		}

		overallPercent := 0
		if totalBytes > 0 {
			overallPercent = int((downloadedBytes * 100) / totalBytes)
		}

		// Calculate download speed (MB/s) with moving average smoothing
		now := time.Now()
		timeDelta := now.Sub(lastSpeedCheck).Seconds()

		if timeDelta >= 1.0 {
			bytesDelta := downloadedBytes - lastTotalBytes
			if bytesDelta > 0 {
				rawSpeed := float64(bytesDelta) / timeDelta / (1024 * 1024)
				speedSamples = append(speedSamples, rawSpeed)
				if len(speedSamples) > 3 {
					speedSamples = speedSamples[1:]
				}

				var sum float64
				for _, s := range speedSamples {
					sum += s
				}
				currentSpeedMbps = sum / float64(len(speedSamples))
			}

			lastTotalBytes = downloadedBytes
			lastSpeedCheck = now
		}

		// Throttle broadcasts: every 500ms OR 5% change OR completion events
		isCompletion := strings.Contains(strings.ToLower(msg.Status), "complete") ||
			msg.Status == "Already exists"
		shouldBroadcast := now.Sub(lastBroadcast) >= 500*time.Millisecond ||
			abs(overallPercent-lastPercent) >= 5 ||
			isCompletion

		if shouldBroadcast && u.options.OnPullProgress != nil {
			u.sendPullProgress(req.ContainerID, layerStatus, overallPercent, currentSpeedMbps)
			lastBroadcast = now
			lastPercent = overallPercent
		}
	}

	return nil
}

// sendPullProgress sends detailed layer progress.
func (u *Updater) sendPullProgress(containerID string, layers map[string]*LayerProgress, overallPercent int, speedMbps float64) {
	if u.options.OnPullProgress == nil {
		return
	}

	// Build layer list with status counts
	layerList := make([]*LayerProgress, 0, len(layers))
	var downloading, extracting, complete, cached int

	for _, layer := range layers {
		layerList = append(layerList, layer)

		switch layer.Status {
		case "Downloading":
			downloading++
		case "Extracting":
			extracting++
		case "Already exists":
			cached++
		case "Pull complete", "Download complete":
			complete++
		}
	}

	// Sort layers by priority (active layers first) for consistent display
	// Priority: Downloading > Extracting > Waiting > Pull complete > Already exists
	sortLayersByPriority(layerList)

	// Truncate to 20 layers for network efficiency (matches Python behavior)
	// UI only displays top 15, so sending all 50+ layers is wasteful
	totalLayers := len(layerList)
	remainingLayers := 0
	if len(layerList) > 20 {
		remainingLayers = len(layerList) - 20
		layerList = layerList[:20]
	}

	// Build summary message
	var summary string
	if downloading > 0 {
		summary = fmt.Sprintf("Downloading %d of %d layers (%d%%)", downloading, totalLayers, overallPercent)
	} else if extracting > 0 {
		summary = fmt.Sprintf("Extracting %d of %d layers (%d%%)", extracting, totalLayers, overallPercent)
	} else if complete+cached == totalLayers && totalLayers > 0 {
		if cached > 0 {
			summary = fmt.Sprintf("Pull complete (%d layers, %d cached)", totalLayers, cached)
		} else {
			summary = fmt.Sprintf("Pull complete (%d layers)", totalLayers)
		}
	} else {
		summary = fmt.Sprintf("Pulling image (%d%%)", overallPercent)
	}

	u.options.OnPullProgress(PullProgressEvent{
		ContainerID:     truncateID(containerID),
		OverallProgress: overallPercent,
		Layers:          layerList,
		TotalLayers:     totalLayers,
		RemainingLayers: remainingLayers,
		Summary:         summary,
		SpeedMbps:       speedMbps,
	})
}

// sortLayersByPriority sorts layers by status priority (active layers first).
func sortLayersByPriority(layers []*LayerProgress) {
	priorityMap := map[string]int{
		"Downloading":       0,
		"Extracting":        1,
		"Verifying Checksum": 2,
		"Download complete":  3,
		"Pull complete":      4,
		"Already exists":     5,
		"Waiting":            6,
		"Pulling fs layer":   7,
	}

	// Simple insertion sort (typically < 50 layers)
	for i := 1; i < len(layers); i++ {
		j := i
		for j > 0 {
			pi := priorityMap[layers[j-1].Status]
			pj := priorityMap[layers[j].Status]
			// Use 99 for unknown statuses to sort them last
			if pi == 0 && layers[j-1].Status != "Downloading" {
				pi = 99
			}
			if pj == 0 && layers[j].Status != "Downloading" {
				pj = 99
			}
			if pi <= pj {
				break
			}
			layers[j-1], layers[j] = layers[j], layers[j-1]
			j--
		}
	}
}

// sendProgress sends a progress event if callback is registered.
func (u *Updater) sendProgress(stage, message string) {
	if u.options.OnProgress != nil {
		u.options.OnProgress(ProgressEvent{
			Stage:   stage,
			Message: message,
		})
	}
}

func (u *Updater) failResult(containerID string, err error) *UpdateResult {
	u.sendProgress(StageFailed, err.Error())

	return &UpdateResult{
		Success:        false,
		OldContainerID: truncateID(containerID),
		Error:          err.Error(),
	}
}

// failResultRolledBack creates a failed result with rollback indicator.
// RolledBack is only true when the restore actually succeeded (restoreErr == nil);
// a failed restore is surfaced in the error message so callers aren't misled.
func (u *Updater) failResultRolledBack(containerID string, err error, restoreErr error) *UpdateResult {
	u.sendProgress(StageRollback, err.Error())

	errMsg := err.Error()
	if restoreErr != nil {
		errMsg = fmt.Sprintf("%s (rollback also failed: %v)", errMsg, restoreErr)
	}

	return &UpdateResult{
		Success:        false,
		OldContainerID: truncateID(containerID),
		RolledBack:     restoreErr == nil,
		Error:          errMsg,
	}
}

// abs returns the absolute value of an integer.
func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// rollback restores the provider and recovers its dependents. RolledBack on the
// result means the provider was restored; dependents are reported separately.
func (u *Updater) rollback(
	ctx context.Context,
	containerID string,
	cause error,
	backupName string,
	containerName string,
	wasRunning bool,
	dependents []DependentContainer,
	stopTimeout int,
) *UpdateResult {
	restoreErr := RestoreBackup(ctx, u.cli, u.log, backupName, containerName, wasRunning)

	var notRecovered []string
	if restoreErr != nil {
		notRecovered = runningDependentNames(dependents)
	} else {
		notRecovered = RecoverDependents(ctx, u.cli, u.log, dependents, containerID, containerName, stopTimeout)
	}
	return withDependentsNotRecovered(u.failResultRolledBack(containerID, cause, restoreErr), notRecovered)
}

// recoverFromBackupFailure handles CreateBackup stopping the provider and then
// failing to rename it, which would otherwise leave it stopped. CreateBackup also
// continues past a failed stop, so the provider's actual state decides.
func (u *Updater) recoverFromBackupFailure(
	ctx context.Context,
	containerID string,
	containerName string,
	cause error,
	wasRunning bool,
	dependents []DependentContainer,
	stopTimeout int,
) *UpdateResult {
	result := u.failResult(containerID, cause)
	if !wasRunning || u.isRunning(ctx, containerID, true) {
		return result
	}
	if _, err := u.cli.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		u.log.WithError(err).Errorf("CRITICAL: Failed to restart %s after backup failure", containerName)
		result.Error = fmt.Sprintf("%s (restart also failed: %v)", result.Error, err)
	}
	return withDependentsNotRecovered(result, RecoverDependents(ctx, u.cli, u.log, dependents, containerID, containerName, stopTimeout))
}

func (u *Updater) isRunning(ctx context.Context, containerID string, fallback bool) bool {
	inspectResult, err := u.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	inspect := inspectResult.Container
	if err != nil || inspect.State == nil {
		u.log.WithError(err).Warnf("Cannot read state of %s", truncateID(containerID))
		return fallback
	}
	return inspect.State.Running
}

func withDependentsNotRecovered(result *UpdateResult, names []string) *UpdateResult {
	if len(names) > 0 {
		result.FailedDependents = names
		result.Error = fmt.Sprintf("%s (dependents not recovered: %s)", result.Error, strings.Join(names, ", "))
	}
	return result
}

// createWithLegacyMAC creates the container on a daemon below API 1.44, which reads the MAC only
// from the top-level field.
func (u *Updater) createWithLegacyMAC(ctx context.Context, opts client.ContainerCreateOptions, mac network.HardwareAddr) (client.ContainerCreateResult, error) {
	legacy, err := sharedDocker.LegacyMACClient(u.cli, mac, nil)
	if err != nil {
		return client.ContainerCreateResult{}, err
	}
	defer legacy.Close()
	return legacy.ContainerCreate(ctx, opts)
}
