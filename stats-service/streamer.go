package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	dockerpkg "github.com/darthnorse/dockmon-shared/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// ContainerInfo holds basic container information
type ContainerInfo struct {
	ID     string
	Name   string
	HostID string
}

// StreamManager manages persistent stats streams for all containers
type StreamManager struct {
	cache      *StatsCache
	clients    map[string]*client.Client // hostID -> Docker client
	clientsMu  sync.RWMutex
	hostNames  map[string]string // hostID -> host name (for logging)
	hostNamesMu sync.RWMutex
	streams    map[string]context.CancelFunc // composite key (hostID:containerID) -> cancel function
	streamsMu  sync.RWMutex
	containers map[string]*ContainerInfo // composite key (hostID:containerID) -> info
	containersMu sync.RWMutex
}

// NewStreamManager creates a new stream manager
func NewStreamManager(cache *StatsCache) *StreamManager {
	return &StreamManager{
		cache:      cache,
		clients:    make(map[string]*client.Client),
		hostNames:  make(map[string]string),
		streams:    make(map[string]context.CancelFunc),
		containers: make(map[string]*ContainerInfo),
	}
}

// AddDockerHost adds a Docker host client
func (sm *StreamManager) AddDockerHost(hostID, hostName, hostAddress, tlsCACert, tlsCert, tlsKey string) error {
	// Create Docker client for this host FIRST (before acquiring lock)
	var cli *client.Client
	var err error

	// Check if it's a local Unix socket (Docker or Podman)
	isLocalSocket := hostAddress == "" ||
		hostAddress == "unix:///var/run/docker.sock" ||
		hostAddress == "unix:///var/run/podman/podman.sock" ||
		strings.HasPrefix(hostAddress, "unix:///run/user/")

	if isLocalSocket {
		// Local Docker/Podman socket - use FromEnv to auto-detect
		cli, err = client.NewClientWithOpts(
			client.FromEnv,
			client.WithAPIVersionNegotiation(),
		)
	} else {
		// Remote Docker host - use shared package with TLS support
		cli, err = dockerpkg.CreateRemoteClient(hostAddress, tlsCACert, tlsCert, tlsKey)
	}

	if err != nil {
		return err
	}

	// Track whether client was successfully stored to prevent leak
	clientStored := false
	defer func() {
		if !clientStored && cli != nil {
			cli.Close()
			log.Printf("Cleaned up unstored Docker client for host %s", truncateID(hostID, 8))
		}
	}()

	// Now that new client is successfully created, acquire lock and swap
	sm.clientsMu.Lock()
	defer sm.clientsMu.Unlock()

	// Close existing client if it exists (only after new one succeeds)
	if existingClient, exists := sm.clients[hostID]; exists {
		existingClient.Close()
		log.Printf("Closed existing Docker client for host %s (%s)", hostName, truncateID(hostID, 8))
	}

	sm.clients[hostID] = cli
	clientStored = true // Mark as successfully stored

	// Store host name for logging
	sm.hostNamesMu.Lock()
	sm.hostNames[hostID] = hostName
	sm.hostNamesMu.Unlock()

	log.Printf("Added Docker host: %s (%s) at %s", hostName, truncateID(hostID, 8), hostAddress)

	// Initialize host stats with zero values so the host appears immediately in the UI
	sm.cache.UpdateHostStats(&HostStats{
		HostID:         hostID,
		ContainerCount: 0,
	})

	return nil
}

// RemoveDockerHost removes a Docker host client and stops all its streams
func (sm *StreamManager) RemoveDockerHost(hostID string) {
	// First, find all containers for this host
	sm.containersMu.RLock()
	containersToStop := make([]string, 0)
	for compositeKey, info := range sm.containers {
		if info.HostID == hostID {
			containersToStop = append(containersToStop, compositeKey)
		}
	}
	sm.containersMu.RUnlock()

	// Stop all streams for containers on this host
	// Do this BEFORE closing the client to avoid streams trying to use a closed client
	for _, compositeKey := range containersToStop {
		// Extract container ID from composite key (format: hostID:containerID)
		parts := strings.SplitN(compositeKey, ":", 2)
		if len(parts) == 2 {
			sm.StopStream(parts[1], parts[0]) // containerID, hostID
		}
	}

	// Now close and remove the Docker client
	sm.clientsMu.Lock()
	defer sm.clientsMu.Unlock()
	if cli, exists := sm.clients[hostID]; exists {
		hostName := sm.getHostName(hostID)
		cli.Close()
		delete(sm.clients, hostID)
		log.Printf("Removed Docker host: %s (%s)", hostName, truncateID(hostID, 8))
	}

	// Remove host name
	sm.hostNamesMu.Lock()
	delete(sm.hostNames, hostID)
	sm.hostNamesMu.Unlock()

	// Remove all stats for this host from cache
	sm.cache.RemoveHostStats(hostID)
}

// StartStream starts a persistent stats stream for a container
func (sm *StreamManager) StartStream(ctx context.Context, containerID, containerName, hostID string) error {
	// Create composite key to support containers with duplicate IDs on different hosts
	compositeKey := fmt.Sprintf("%s:%s", hostID, containerID)

	// Acquire locks in consistent order: clientsMu → streamsMu → containersMu (when needed)
	sm.clientsMu.RLock()
	sm.streamsMu.Lock()

	// Check if stream already exists
	if _, exists := sm.streams[compositeKey]; exists {
		sm.streamsMu.Unlock()
		sm.clientsMu.RUnlock()
		return nil // Already streaming
	}

	// Check if client exists
	_, clientExists := sm.clients[hostID]
	if !clientExists {
		sm.streamsMu.Unlock()
		sm.clientsMu.RUnlock()
		return fmt.Errorf("no Docker client registered for host %s", truncateID(hostID, 8))
	}

	// Create cancellable context for this stream
	streamCtx, cancel := context.WithCancel(ctx) // #nosec G118
	sm.streams[compositeKey] = cancel

	// Release locks before acquiring containersMu to prevent nested locking
	sm.streamsMu.Unlock()
	sm.clientsMu.RUnlock()

	// Store container info with separate lock
	sm.containersMu.Lock()
	sm.containers[compositeKey] = &ContainerInfo{
		ID:     containerID,
		Name:   containerName,
		HostID: hostID,
	}
	sm.containersMu.Unlock()

	// Start streaming goroutine (no locks held)
	go sm.streamStats(streamCtx, containerID, containerName, hostID)

	hostName := sm.getHostName(hostID)
	log.Printf("Started stats stream for container %s (%s) on host %s (%s)", containerName, truncateID(containerID, 12), hostName, truncateID(hostID, 8))
	return nil
}

// StopStream stops the stats stream for a container
func (sm *StreamManager) StopStream(containerID, hostID string) {
	// Create composite key to support containers with duplicate IDs on different hosts
	compositeKey := fmt.Sprintf("%s:%s", hostID, containerID)

	sm.streamsMu.Lock()
	defer sm.streamsMu.Unlock()
	cancel, exists := sm.streams[compositeKey]
	if exists {
		cancel()
		delete(sm.streams, compositeKey)
	}

	sm.containersMu.Lock()
	defer sm.containersMu.Unlock()
	delete(sm.containers, compositeKey)

	// Remove from cache
	sm.cache.RemoveContainerStats(containerID, hostID)

	log.Printf("Stopped stats stream for container %s", truncateID(containerID, 12))
}

// streamStats maintains a persistent stats stream for a single container
func (sm *StreamManager) streamStats(ctx context.Context, containerID, containerName, hostID string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("Recovered from panic in stats stream for %s: %v", truncateID(containerID, 12), r)
		}
	}()

	// Retry loop - restart stream if it fails
	backoff := time.Second
	maxBackoff := 30 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Get current Docker client (may have changed if host was updated)
		sm.clientsMu.RLock()
		cli, ok := sm.clients[hostID]
		sm.clientsMu.RUnlock() // Manual unlock needed - we're in a loop

		if !ok {
			hostName := sm.getHostName(hostID)
			log.Printf("No Docker client for host %s (%s) (container %s), retrying in %v", hostName, truncateID(hostID, 8), truncateID(containerID, 12), backoff)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}

		// Open stats stream
		stats, err := cli.ContainerStats(ctx, containerID, true) // stream=true
		if client.IsErrNotFound(err) {
			log.Printf("Stats stream for %s ended: container no longer exists", truncateID(containerID, 12))
			sm.forgetEndedStream(ctx, containerID, hostID)
			return
		}
		if err != nil {
			log.Printf("Error opening stats stream for %s: %v (retrying in %v)", truncateID(containerID, 12), err, backoff)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}

		// Reset backoff on successful connection
		backoff = time.Second

		// Read stats from stream
		decoder := json.NewDecoder(stats.Body)

		for {
			select {
			case <-ctx.Done():
				stats.Body.Close()
				return
			default:
			}

			var stat container.StatsResponse
			if err := decoder.Decode(&stat); err != nil {
				stats.Body.Close()
				if err == io.EOF || err == context.Canceled {
					log.Printf("Stats stream ended for %s", truncateID(containerID, 12))
				} else {
					log.Printf("Error decoding stats for %s: %v", truncateID(containerID, 12), err)
				}
				break // Break inner loop, will retry in outer loop
			}

			// Calculate and cache stats
			sm.processStats(&stat, containerID, containerName, hostID)
		}

		// Brief pause before reconnecting
		if !sleepCtx(ctx, time.Second) {
			return
		}
	}
}

// forgetEndedStream drops a stream whose container is gone, as StopStream would. A cancelled ctx
// means StopStream or StopAllStreams already removed it, and the key may now belong to a new stream.
func (sm *StreamManager) forgetEndedStream(ctx context.Context, containerID, hostID string) {
	compositeKey := fmt.Sprintf("%s:%s", hostID, containerID)

	sm.streamsMu.Lock()
	defer sm.streamsMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if cancel, exists := sm.streams[compositeKey]; exists {
		cancel()
		delete(sm.streams, compositeKey)
	}

	sm.containersMu.Lock()
	defer sm.containersMu.Unlock()
	delete(sm.containers, compositeKey)

	sm.cache.RemoveContainerStats(containerID, hostID)
}

// sleepCtx waits for d and reports false if ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// processStats calculates metrics from raw Docker stats
// Now uses shared package for consistent calculation across all hosts
func (sm *StreamManager) processStats(stat *container.StatsResponse, containerID, containerName, hostID string) {
	// Use shared package for all stats calculations
	result := dockerpkg.CalculateStats(stat)

	// Update cache with calculated stats
	sm.cache.UpdateContainerStats(&ContainerStats{
		ContainerID:   containerID,
		ContainerName: containerName,
		HostID:        hostID,
		CPUPercent:    dockerpkg.RoundToDecimal(result.CPUPercent, 1),
		MemoryUsage:   result.MemoryUsage,
		MemoryLimit:   result.MemoryLimit,
		MemoryPercent: dockerpkg.RoundToDecimal(result.MemoryPercent, 1),
		NetworkRx:     result.NetworkRx,
		NetworkTx:     result.NetworkTx,
		DiskRead:      result.DiskRead,
		DiskWrite:     result.DiskWrite,
	})
}


// GetStreamCount returns the number of active streams
func (sm *StreamManager) GetStreamCount() int {
	sm.streamsMu.RLock()
	defer sm.streamsMu.RUnlock()
	return len(sm.streams)
}

// getHostName safely retrieves the host name for logging (returns truncated ID if name not found)
func (sm *StreamManager) getHostName(hostID string) string {
	sm.hostNamesMu.RLock()
	defer sm.hostNamesMu.RUnlock()
	if name, ok := sm.hostNames[hostID]; ok {
		return name
	}
	return truncateID(hostID, 8) // Fallback to short ID
}

// HasHost checks if a Docker host is registered
func (sm *StreamManager) HasHost(hostID string) bool {
	sm.clientsMu.RLock()
	defer sm.clientsMu.RUnlock()
	_, exists := sm.clients[hostID]
	return exists
}

// DockerRootDir returns the daemon data-root for a registered host, the
// filesystem whose exhaustion takes containers down.
func (sm *StreamManager) DockerRootDir(ctx context.Context, hostID string) (string, error) {
	sm.clientsMu.RLock()
	cli, ok := sm.clients[hostID]
	sm.clientsMu.RUnlock()
	if !ok {
		return "", fmt.Errorf("no Docker client for host %s", truncateID(hostID, 8))
	}
	info, err := cli.Info(ctx)
	if err != nil {
		return "", err
	}
	return info.DockerRootDir, nil
}

// StopAllStreams stops all active streams and closes all Docker clients
func (sm *StreamManager) StopAllStreams() {
	// Stop all streams
	sm.streamsMu.Lock()
	for containerID, cancel := range sm.streams {
		cancel()
		log.Printf("Stopped stream for %s", truncateID(containerID, 12))
	}
	sm.streams = make(map[string]context.CancelFunc)
	sm.streamsMu.Unlock()

	// Close all Docker clients
	sm.clientsMu.Lock()
	for hostID, cli := range sm.clients {
		hostName := sm.getHostName(hostID)
		cli.Close()
		log.Printf("Closed Docker client for host %s (%s)", hostName, truncateID(hostID, 8))
	}
	sm.clients = make(map[string]*client.Client)
	sm.clientsMu.Unlock()

	// Clear all host names
	sm.hostNamesMu.Lock()
	sm.hostNames = make(map[string]string)
	sm.hostNamesMu.Unlock()
}

func min(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
