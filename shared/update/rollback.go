package update

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/moby/moby/client"
	"github.com/sirupsen/logrus"
)

// CreateBackup stops the container and renames it to a backup name.
// Returns the backup name for later restoration or cleanup.
func CreateBackup(
	ctx context.Context,
	cli *client.Client,
	log *logrus.Logger,
	containerID string,
	containerName string,
	stopTimeout int,
) (string, error) {
	backupName := fmt.Sprintf("%s-dockmon-backup-%d", containerName, time.Now().Unix())

	// Stop container gracefully
	log.Debugf("Stopping container %s", truncateID(containerID))
	stopTimeoutInt := stopTimeout
	if _, err := cli.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &stopTimeoutInt}); err != nil {
		log.WithError(err).Warn("Failed to stop container gracefully, continuing with rename")
	}

	// Rename to backup name to free the original name
	log.Debugf("Renaming container to backup: %s", backupName)
	if _, err := cli.ContainerRename(ctx, containerID, client.ContainerRenameOptions{NewName: backupName}); err != nil {
		return "", fmt.Errorf("failed to rename container to backup: %w", err)
	}

	log.Infof("Created backup: %s (original: %s)", backupName, containerName)
	return backupName, nil
}

// RestoreBackup restores the backup container to its original name. It only
// starts the container when it was running before the update (wasRunning), so
// a container that was stopped stays stopped. Returns an error if the restore
// did not fully succeed so callers can report rollback status truthfully.
func RestoreBackup(
	ctx context.Context,
	cli *client.Client,
	log *logrus.Logger,
	backupName string,
	originalName string,
	wasRunning bool,
) error {
	log.Warnf("Restoring backup %s to %s", backupName, originalName)

	// Find backup container
	backupID, err := GetContainerByName(ctx, cli, backupName)
	if err != nil {
		log.WithError(err).Errorf("CRITICAL: Failed to find backup container %s", backupName)
		return fmt.Errorf("failed to find backup container %s: %w", backupName, err)
	}
	if backupID == "" {
		log.Errorf("CRITICAL: backup container %s not found", backupName)
		return fmt.Errorf("backup container %s not found", backupName)
	}

	// Inspect backup to check its state
	backupInspectResult, err := cli.ContainerInspect(ctx, backupID, client.ContainerInspectOptions{})
	backupInspect := backupInspectResult.Container
	if err != nil {
		log.WithError(err).Errorf("Failed to inspect backup container %s", backupName)
		return fmt.Errorf("failed to inspect backup container %s: %w", backupName, err)
	}

	// Handle various backup states
	backupStatus := backupInspect.State.Status
	log.Infof("Backup container %s status: %s", backupName, backupStatus)

	switch backupStatus {
	case "running":
		log.Warn("Backup is running (unexpected), stopping first")
		stopTimeout := 10
		if _, err := cli.ContainerStop(ctx, backupID, client.ContainerStopOptions{Timeout: &stopTimeout}); err != nil {
			cli.ContainerKill(ctx, backupID, client.ContainerKillOptions{Signal: "SIGKILL"})
		}
	case "restarting", "dead":
		log.Warnf("Backup in %s state, killing", backupStatus)
		cli.ContainerKill(ctx, backupID, client.ContainerKillOptions{Signal: "SIGKILL"})
	}

	// Remove any container with the original name (failed new container)
	existingID, _ := GetContainerByName(ctx, cli, originalName)
	if existingID != "" {
		log.Debugf("Removing failed container %s to restore backup", truncateID(existingID))
		cli.ContainerRemove(ctx, existingID, client.ContainerRemoveOptions{Force: true})
	}

	// Rename backup to original name
	if _, err := cli.ContainerRename(ctx, backupID, client.ContainerRenameOptions{NewName: originalName}); err != nil {
		log.WithError(err).Errorf("CRITICAL: Failed to rename backup to %s", originalName)
		return fmt.Errorf("failed to rename backup to %s: %w", originalName, err)
	}

	// Only restart if the container was running before the update (Issue #90).
	if !wasRunning {
		log.Infof("Restored backup %s left stopped (was not running before update)", originalName)
		log.Warnf("Successfully restored backup to %s", originalName)
		return nil
	}

	// Start the restored container
	if _, err := cli.ContainerStart(ctx, backupID, client.ContainerStartOptions{}); err != nil {
		log.WithError(err).Errorf("CRITICAL: Failed to start restored container %s", originalName)
		return fmt.Errorf("failed to start restored container %s: %w", originalName, err)
	}

	log.Warnf("Successfully restored backup to %s", originalName)
	return nil
}

// RemoveBackup removes the backup container after successful update.
func RemoveBackup(
	ctx context.Context,
	cli *client.Client,
	log *logrus.Logger,
	backupName string,
) {
	backupID, err := GetContainerByName(ctx, cli, backupName)
	if err != nil || backupID == "" {
		log.WithError(err).Warnf("Backup container %s not found for cleanup", backupName)
		return
	}

	if _, err := cli.ContainerRemove(ctx, backupID, client.ContainerRemoveOptions{Force: true}); err != nil {
		log.WithError(err).Warnf("Failed to remove backup container %s", backupName)
	} else {
		log.Infof("Removed backup container %s", backupName)
	}
}

// GetContainerByName finds a container by name and returns its ID.
// Returns empty string if not found.
func GetContainerByName(ctx context.Context, cli *client.Client, name string) (string, error) {
	containers, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("name", "^/"+regexp.QuoteMeta(name)+"$"),
	})
	if err != nil {
		return "", fmt.Errorf("failed to list containers: %w", err)
	}

	if len(containers.Items) == 0 {
		return "", nil
	}

	return containers.Items[0].ID, nil
}

// truncateID truncates a container ID to 12 characters.
func truncateID(id string) string {
	if len(id) >= 12 {
		return id[:12]
	}
	return id
}
