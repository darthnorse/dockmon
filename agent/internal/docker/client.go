package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/darthnorse/dockmon-agent/internal/config"
	sharedDocker "github.com/darthnorse/dockmon-shared/docker"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

// Client wraps the Docker client with agent-specific functionality
type Client struct {
	cli *client.Client
	log *logrus.Logger

	// Cached values for efficiency - detected once, reused
	isPodmanCache   *bool  // Podman detection result
	podmanMu        sync.Mutex
	apiVersionCache string // Docker API version
	apiVersionMu    sync.Mutex

	// startedAt: container ID → last-started timestamp; seeded by the
	// event watcher so ListContainers can skip per-container inspects.
	startedAtMu sync.RWMutex
	startedAt   map[string]string

	// env: container ID → parsed env vars. Env is immutable for a container
	// ID's lifetime (recreate yields a new ID), so we inspect once per
	// first-sight and cache forever — same model as startedAt above.
	envMu sync.RWMutex
	env   map[string]map[string]string
}

// NewClient creates a new Docker client using shared package
func NewClient(cfg *config.Config, log *logrus.Logger) (*Client, error) {
	var cli *client.Client
	var err error

	// Use shared package for client creation
	if cfg.DockerHost == "" || cfg.DockerHost == "unix:///var/run/docker.sock" {
		// Local Docker socket
		cli, err = sharedDocker.CreateLocalClient()
	} else if cfg.DockerTLSVerify && cfg.DockerCertPath != "" {
		// Remote with TLS - need to read cert files
		// For now, this is simplified - in production we'd read the PEM files
		return nil, fmt.Errorf("TLS configuration not yet implemented for agent")
	} else {
		// Remote without TLS (or basic connection)
		cli, err = sharedDocker.CreateRemoteClient(cfg.DockerHost, "", "", "")
	}

	if err != nil {
		return nil, fmt.Errorf("failed to create Docker client: %w", err)
	}

	return &Client{
		cli:       cli,
		log:       log,
		startedAt: make(map[string]string),
		env:       make(map[string]map[string]string),
	}, nil
}

// LookupStartedAt returns the cached timestamp, or "", false on miss.
func (c *Client) LookupStartedAt(id string) (string, bool) {
	c.startedAtMu.RLock()
	defer c.startedAtMu.RUnlock()
	s, ok := c.startedAt[id]
	return s, ok
}

// RecordStartedAt caches a container's last-started timestamp.
func (c *Client) RecordStartedAt(id, startedAt string) {
	if id == "" || startedAt == "" {
		return
	}
	c.startedAtMu.Lock()
	c.startedAt[id] = startedAt
	c.startedAtMu.Unlock()
}

// EvictContainerCache drops a container's cached state.
func (c *Client) EvictContainerCache(id string) {
	c.startedAtMu.Lock()
	delete(c.startedAt, id)
	c.startedAtMu.Unlock()
	c.envMu.Lock()
	delete(c.env, id)
	c.envMu.Unlock()
}

// ResetStartedAtCache clears the cache. Called on (re)connect because
// Docker streams events from "now"; entries from before the gap may be stale.
// Also clears the env cache; env is immutable per container ID but a missed
// destroy event during disconnect could leave stale entries for IDs that no
// longer exist, so we re-derive on reconnect alongside startedAt.
func (c *Client) ResetStartedAtCache() {
	c.startedAtMu.Lock()
	c.startedAt = make(map[string]string)
	c.startedAtMu.Unlock()
	c.envMu.Lock()
	c.env = make(map[string]map[string]string)
	c.envMu.Unlock()
}

// LookupEnv returns the cached env map for a container, or nil/false on miss.
// Env is immutable for a container ID's lifetime (set at create time).
func (c *Client) LookupEnv(id string) (map[string]string, bool) {
	c.envMu.RLock()
	defer c.envMu.RUnlock()
	e, ok := c.env[id]
	return e, ok
}

// RecordEnv caches a container's parsed env vars. Callers must pass a
// non-nil map; nil is treated as "no record made". An empty (non-nil) map
// is recorded as "container has no env vars" and prevents re-inspecting
// on every list.
func (c *Client) RecordEnv(id string, env map[string]string) {
	if id == "" || env == nil {
		return
	}
	c.envMu.Lock()
	c.env[id] = env
	c.envMu.Unlock()
}

// parseEnvList converts Docker's "KEY=VALUE" env array into a map.
// Lines without '=' are skipped (Docker's format always includes '=' for
// real env vars; anomalies indicate malformed input).
func parseEnvList(envList []string) map[string]string {
	env := make(map[string]string, len(envList))
	for _, line := range envList {
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		env[line[:idx]] = line[idx+1:]
	}
	return env
}

// Close closes the Docker client
func (c *Client) Close() error {
	return c.cli.Close()
}

// RawClient returns the underlying Docker SDK client.
// This is used by the shared update package which requires the raw client.
func (c *Client) RawClient() *client.Client {
	return c.cli
}

// SystemInfo contains Docker host system information
type SystemInfo struct {
	Hostname        string   // Docker host's hostname (not container hostname)
	HostIPs         []string // All non-loopback host IPs
	OSType          string
	OSVersion       string
	KernelVersion   string
	DockerVersion   string
	DaemonStartedAt string
	TotalMemory     int64
	NumCPUs         int
}

// GetHostIPs detects all non-loopback IPv4 addresses of the host.
// Filters out Docker/container/overlay network interfaces.
// Returns nil if no suitable IPs are found.
func GetHostIPs() []string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	seen := make(map[string]bool)
	var ips []string

	for _, iface := range interfaces {
		// Skip loopback, down interfaces, and Docker-related interfaces
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if iface.Flags&net.FlagUp == 0 {
			continue
		}

		name := iface.Name
		if name == "docker0" || name == "docker_gwbridge" || name == "cni0" ||
			strings.HasPrefix(name, "veth") ||
			strings.HasPrefix(name, "br-") ||
			strings.HasPrefix(name, "virbr") ||
			strings.HasPrefix(name, "flannel") ||
			strings.HasPrefix(name, "cali") ||
			strings.HasPrefix(name, "cni-") ||
			strings.HasPrefix(name, "weave") ||
			strings.HasPrefix(name, "podman") ||
			strings.HasPrefix(name, "vxlan") ||
			strings.HasPrefix(name, "tunl") {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}

			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.To4() == nil {
				continue
			}

			ipStr := ip.String()
			if !seen[ipStr] {
				seen[ipStr] = true
				ips = append(ips, ipStr)
			}
		}
	}

	return ips
}

// GetHostIPsFromProc parses /proc/net/fib_trie for /32 host LOCAL entries
// to detect host IP addresses. Filters out 127.x (loopback) and 169.254.x
// (link-local).
func GetHostIPsFromProc(procPath string) []string {
	var fibPath string
	if procPath != "/proc" {
		fibPath = procPath + "/1/net/fib_trie"
	} else {
		fibPath = procPath + "/net/fib_trie"
	}
	data, err := os.ReadFile(fibPath)
	if err != nil {
		return nil
	}

	seen := make(map[string]bool)
	var ips []string
	var lastIP string

	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		// Match lines like "|-- X.X.X.X"
		if strings.HasPrefix(line, "|-- ") {
			lastIP = strings.TrimPrefix(line, "|-- ")
			continue
		}
		// Also match lines like "+-- X.X.X.X" at root level
		if strings.HasPrefix(line, "+-- ") {
			candidate := strings.TrimPrefix(line, "+-- ")
			// fib_trie root entries have format "X.X.X.X/N" - skip these
			if strings.Contains(candidate, "/") {
				lastIP = ""
				continue
			}
			lastIP = candidate
			continue
		}

		if lastIP != "" && strings.Contains(line, "/32 host LOCAL") {
			if strings.HasPrefix(lastIP, "127.") || strings.HasPrefix(lastIP, "169.254.") {
				lastIP = ""
				continue
			}
			if net.ParseIP(lastIP) == nil {
				lastIP = ""
				continue
			}
			if !seen[lastIP] {
				seen[lastIP] = true
				ips = append(ips, lastIP)
			}
			lastIP = ""
			continue
		}

		// Reset candidate on non-matching lines (but only if it's a substantive line)
		if len(line) > 0 && !strings.HasPrefix(line, "|") && !strings.HasPrefix(line, "+") {
			lastIP = ""
		}
	}

	return ips
}

// FilterDockerNetworkIPs removes IPs that fall within Docker/Podman network subnets.
// Queries the Docker daemon for all network subnets and filters out any detected IPs
// that belong to them (bridge gateways, container IPs, etc.).
// Returns the original list unchanged if the Docker query fails.
func (c *Client) FilterDockerNetworkIPs(ctx context.Context, ips []string) []string {
	if len(ips) == 0 {
		return ips
	}

	networks, err := c.cli.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		c.log.WithError(err).Debug("Failed to list networks for IP filtering, returning all IPs")
		return ips
	}

	var subnets []*net.IPNet
	for _, n := range networks.Items {
		for _, cfg := range n.IPAM.Config {
			if !cfg.Subnet.IsValid() {
				continue
			}
			_, subnet, err := net.ParseCIDR(cfg.Subnet.String())
			if err != nil {
				continue
			}
			subnets = append(subnets, subnet)
		}
	}

	if len(subnets) == 0 {
		return ips
	}

	var filtered []string
	for _, ipStr := range ips {
		ip := net.ParseIP(ipStr)
		if ip == nil {
			continue
		}
		inDockerNetwork := false
		for _, subnet := range subnets {
			if subnet.Contains(ip) {
				inDockerNetwork = true
				break
			}
		}
		if !inDockerNetwork {
			filtered = append(filtered, ipStr)
		}
	}

	return filtered
}

// GetEngineID returns the unique Docker engine ID
func (c *Client) GetEngineID(ctx context.Context) (string, error) {
	infoResult, err := c.cli.Info(ctx, client.InfoOptions{})
	info := infoResult.Info
	if err != nil {
		return "", fmt.Errorf("failed to get Docker info: %w", err)
	}
	return info.ID, nil
}

// GetDockerRootDir returns the daemon's data-root (e.g. /var/lib/docker),
// the filesystem that fills up and takes containers down.
func (c *Client) GetDockerRootDir(ctx context.Context) (string, error) {
	infoResult, err := c.cli.Info(ctx, client.InfoOptions{})
	info := infoResult.Info
	if err != nil {
		return "", fmt.Errorf("failed to get Docker info: %w", err)
	}
	return info.DockerRootDir, nil
}

// GetSystemInfo collects system information from Docker daemon
// Matches the data collected by legacy hosts in monitor.py
func (c *Client) GetSystemInfo(ctx context.Context) (*SystemInfo, error) {
	// Get system info from Docker
	infoResult, err := c.cli.Info(ctx, client.InfoOptions{})
	info := infoResult.Info
	if err != nil {
		return nil, fmt.Errorf("failed to get Docker info: %w", err)
	}

	// Get version info
	version, err := c.cli.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get Docker version: %w", err)
	}

	sysInfo := &SystemInfo{
		Hostname:      info.Name, // Docker host's actual hostname
		HostIPs:       GetHostIPs(),
		OSType:        info.OSType,
		OSVersion:     info.OperatingSystem,
		KernelVersion: info.KernelVersion,
		DockerVersion: version.Version,
		TotalMemory:   info.MemTotal,
		NumCPUs:       info.NCPU,
	}

	// Get daemon start time from bridge network creation time
	// This matches the approach in monitor.py
	networks, err := c.cli.NetworkList(ctx, client.NetworkListOptions{})
	if err == nil {
		for _, network := range networks.Items {
			if network.Name == "bridge" {
				sysInfo.DaemonStartedAt = network.Created.Format("2006-01-02T15:04:05.999999999Z07:00")
				break
			}
		}
	}
	// Silently ignore network errors - daemon_started_at is optional

	return sysInfo, nil
}

// GetMyContainerID attempts to determine the agent's own container ID
// by reading /proc/self/cgroup
func (c *Client) GetMyContainerID(ctx context.Context) (string, error) {
	// Read cgroup file to get container ID
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("failed to read cgroup: %w", err)
	}

	// Parse container ID from cgroup
	// Format: 0::/docker/<container_id>
	// or: 12:cpu,cpuacct:/docker/<container_id>
	containerID := parseContainerIDFromCgroup(string(data))
	if containerID == "" {
		return "", fmt.Errorf("could not parse container ID from cgroup")
	}

	return containerID, nil
}

// ContainerWithDigest extends container.Summary with inspect data the container
// LIST endpoint omits. StartedAt and Env come from a container inspect cached
// per container ID; RepoDigests and ImagePlatform from an image inspect made
// once per image each listing.
type ContainerWithDigest struct {
	container.Summary
	RepoDigests []string          `json:"RepoDigests"`
	StartedAt   string            `json:"StartedAt,omitempty"`
	Env         map[string]string `json:"Env,omitempty"`
	// Null when the image could not be inspected; the backend tells that apart from an older agent
	// that omits the key, and then won't trust the image as coming from a registry.
	ImagePlatform *ImagePlatform `json:"ImagePlatform"`
}

// pullMessage keeps the legacy progress bar text that jsonstream.Message no longer decodes.
type pullMessage struct {
	jsonstream.Message
	ProgressMessage string `json:"progress,omitempty"`
}

// ImagePlatform is the platform a container's image was built for, as its image inspect reports it.
type ImagePlatform struct {
	Os           string `json:"Os"`
	Architecture string `json:"Architecture"`
	Variant      string `json:"Variant,omitempty"`
}

type imageInfo struct {
	digests  []string
	platform *ImagePlatform
}

// ListContainers lists all containers with RepoDigests and StartedAt.
// On cancellation it returns a partial result with ctx.Err(); unfilled
// entries are stripped so callers don't see phantom containers.
func (c *Client) ListContainers(ctx context.Context) ([]ContainerWithDigest, error) {
	containers, err := c.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	// singleflight coalesces concurrent first-miss inspects per image.
	var imageGroup singleflight.Group
	var imageCacheMu sync.Mutex
	imageCache := make(map[string]imageInfo)
	inspectImage := func(ctx context.Context, imageID string) imageInfo {
		imageCacheMu.Lock()
		if cached, ok := imageCache[imageID]; ok {
			imageCacheMu.Unlock()
			return cached
		}
		imageCacheMu.Unlock()

		val, _, _ := imageGroup.Do(imageID, func() (any, error) {
			var result imageInfo
			if info, err := c.cli.ImageInspect(ctx, imageID); err == nil {
				result.digests = info.RepoDigests
				result.platform = &ImagePlatform{Os: info.Os, Architecture: info.Architecture, Variant: info.Variant}
			}
			imageCacheMu.Lock()
			imageCache[imageID] = result
			imageCacheMu.Unlock()
			return result, nil
		})
		result, _ := val.(imageInfo)
		return result
	}

	// errgroup is used as a bounded worker pool only; workers return nil.
	const maxConcurrent = 16
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrent)
	result := make([]ContainerWithDigest, len(containers.Items))

	for i, ctr := range containers.Items {
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error {
			if gctx.Err() != nil {
				return nil
			}
			enhanced := ContainerWithDigest{
				Summary:     ctr,
				RepoDigests: []string{},
			}
			if ctr.ImageID != "" {
				image := inspectImage(gctx, ctr.ImageID)
				if image.digests != nil {
					enhanced.RepoDigests = image.digests
				}
				enhanced.ImagePlatform = image.platform
			}
			// Read both caches up front — we want to skip the inspect call
			// only when BOTH startedAt and env are already cached.
			startedAtCached, hasStartedAt := c.LookupStartedAt(ctr.ID)
			envCached, hasEnv := c.LookupEnv(ctr.ID)

			if hasStartedAt {
				enhanced.StartedAt = startedAtCached
			}
			if hasEnv {
				enhanced.Env = envCached
			}

			if !hasStartedAt || !hasEnv {
				if inspectResult, err := c.cli.ContainerInspect(gctx, ctr.ID, client.ContainerInspectOptions{}); err == nil {
					inspect := inspectResult.Container
					if !hasStartedAt && inspect.State != nil {
						// Docker uses "0001-01-01T00:00:00Z" for never-started
						// containers; don't surface that as a real timestamp.
						if startedAt := inspect.State.StartedAt; startedAt != "" && !strings.HasPrefix(startedAt, "0001-01-01") {
							enhanced.StartedAt = startedAt
							c.RecordStartedAt(ctr.ID, startedAt)
						}
					}
					if !hasEnv && inspect.Config != nil {
						env := parseEnvList(inspect.Config.Env)
						enhanced.Env = env
						c.RecordEnv(ctr.ID, env)
					}
				}
			}
			result[i] = enhanced
			return nil
		})
	}
	_ = g.Wait()

	// Use ctx.Err() not gctx.Err(): errgroup also cancels gctx when Wait
	// returns, so gctx.Err() is non-nil even on normal completion.
	if cerr := ctx.Err(); cerr != nil {
		filtered := result[:0]
		for _, entry := range result {
			if entry.ID != "" {
				filtered = append(filtered, entry)
			}
		}
		return filtered, cerr
	}
	return result, nil
}

// InspectContainer inspects a container
func (c *Client) InspectContainer(ctx context.Context, containerID string) (container.InspectResponse, error) {
	inspectResult, err := c.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return container.InspectResponse{}, fmt.Errorf("failed to inspect container: %w", err)
	}
	return inspectResult.Container, nil
}

// InspectContainerRaw returns the daemon's inspect JSON unchanged, so fields the typed API drops
// still reach the backend.
func (c *Client) InspectContainerRaw(ctx context.Context, containerID string) (json.RawMessage, error) {
	inspectResult, err := c.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to inspect container: %w", err)
	}
	return inspectResult.Raw, nil
}

// StartContainer starts a container
func (c *Client) StartContainer(ctx context.Context, containerID string) error {
	if _, err := c.cli.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("failed to start container: %w", err)
	}
	return nil
}

// StopContainer stops a container
func (c *Client) StopContainer(ctx context.Context, containerID string, timeout int) error {
	stopTimeout := timeout
	if _, err := c.cli.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &stopTimeout}); err != nil {
		return fmt.Errorf("failed to stop container: %w", err)
	}
	return nil
}

// RestartContainer restarts a container
func (c *Client) RestartContainer(ctx context.Context, containerID string, timeout int) error {
	stopTimeout := timeout
	if _, err := c.cli.ContainerRestart(ctx, containerID, client.ContainerRestartOptions{Timeout: &stopTimeout}); err != nil {
		return fmt.Errorf("failed to restart container: %w", err)
	}
	return nil
}

// RemoveContainer removes a container
func (c *Client) RemoveContainer(ctx context.Context, containerID string, force bool) error {
	if _, err := c.cli.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: force}); err != nil {
		return fmt.Errorf("failed to remove container: %w", err)
	}
	return nil
}

// KillContainer sends SIGKILL to a container
func (c *Client) KillContainer(ctx context.Context, containerID string) error {
	if _, err := c.cli.ContainerKill(ctx, containerID, client.ContainerKillOptions{Signal: "SIGKILL"}); err != nil {
		return fmt.Errorf("failed to kill container: %w", err)
	}
	return nil
}

// GetContainerLogs retrieves container logs
func (c *Client) GetContainerLogs(ctx context.Context, containerID string, tail string) (string, error) {
	// First, inspect the container to check if it's running with TTY
	// TTY containers return raw logs without multiplexing headers
	inspectResult, err := c.cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	inspect := inspectResult.Container
	if err != nil {
		return "", fmt.Errorf("failed to inspect container: %w", err)
	}

	options := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Timestamps: true,
		Tail:       tail,
	}

	logs, err := c.cli.ContainerLogs(ctx, containerID, options)
	if err != nil {
		return "", fmt.Errorf("failed to get logs: %w", err)
	}
	defer logs.Close()

	// Check if container is using TTY mode
	// TTY mode returns raw logs, non-TTY uses multiplexed format with 8-byte headers
	if inspect.Config != nil && inspect.Config.Tty {
		// TTY mode: read raw logs directly
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, logs); err != nil {
			return "", fmt.Errorf("failed to read logs: %w", err)
		}
		return buf.String(), nil
	}

	// Non-TTY mode: demultiplex stdout/stderr streams
	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, logs); err != nil {
		return "", fmt.Errorf("failed to demultiplex logs: %w", err)
	}

	// Combine stdout and stderr
	result := stdout.String() + stderr.String()
	return result, nil
}

// ContainerStats gets a stats stream for a container
func (c *Client) ContainerStats(ctx context.Context, containerID string, stream bool) (client.ContainerStatsResult, error) {
	return c.cli.ContainerStats(ctx, containerID, client.ContainerStatsOptions{Stream: stream, IncludePreviousSample: !stream})
}

// WatchEvents watches Docker events
func (c *Client) WatchEvents(ctx context.Context) (<-chan events.Message, <-chan error) {
	result := c.cli.Events(ctx, client.EventsListOptions{})
	return result.Messages, result.Err
}

// PullImage pulls a Docker image
func (c *Client) PullImage(ctx context.Context, imageName string) error {
	reader, err := c.cli.ImagePull(ctx, imageName, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("failed to pull image: %w", err)
	}
	defer reader.Close()

	// Read the stream to completion. Docker reports pull failures as in-band
	// error lines over HTTP 200, so we must parse them rather than discard.
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg jsonstream.Message
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if msg.Error != nil {
			return fmt.Errorf("pull error for %s: %s", imageName, msg.Error.Message)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("failed to read pull response: %w", err)
	}

	return nil
}

// PullProgress represents a layer progress event from Docker image pull.
// Docker sends JSON lines with progress info for each layer.
type PullProgress struct {
	ID             string `json:"id"`              // Layer ID (e.g., "a1b2c3d4e5f6")
	Status         string `json:"status"`          // Status message (e.g., "Downloading", "Pull complete")
	Progress       string `json:"progress"`        // Progress bar string (e.g., "[=====>   ]")
	ProgressDetail struct {
		Current int64 `json:"current"` // Bytes downloaded
		Total   int64 `json:"total"`   // Total bytes
	} `json:"progressDetail"`
}

// RegistryAuth contains credentials for authenticating with a Docker registry.
// Used when pulling images from private registries.
type RegistryAuth struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// encodeRegistryAuth encodes registry credentials to base64 JSON format
// required by Docker's ImagePull API.
func encodeRegistryAuth(auth *RegistryAuth) string {
	if auth == nil || auth.Username == "" {
		return ""
	}
	authConfig := registry.AuthConfig{
		Username: auth.Username,
		Password: auth.Password,
	}
	encodedJSON, err := json.Marshal(authConfig)
	if err != nil {
		return ""
	}
	return base64.URLEncoding.EncodeToString(encodedJSON)
}

// PullImageWithProgress pulls a Docker image and calls the callback for each progress event.
// Progress reporting is best-effort - parsing errors don't fail the pull.
// auth is optional - pass nil for public registries.
func (c *Client) PullImageWithProgress(ctx context.Context, imageName string, auth *RegistryAuth, onProgress func(PullProgress)) error {
	pullOpts := client.ImagePullOptions{}
	if encodedAuth := encodeRegistryAuth(auth); encodedAuth != "" {
		pullOpts.RegistryAuth = encodedAuth
		c.log.Debug("Using registry authentication for image pull")
	}

	reader, err := c.cli.ImagePull(ctx, imageName, pullOpts)
	if err != nil {
		return fmt.Errorf("failed to pull image: %w", err)
	}
	defer reader.Close()

	// Parse JSON lines from the progress stream
	scanner := bufio.NewScanner(reader)
	// Increase buffer size for large progress messages
	buf := make([]byte, 64*1024)
	scanner.Buffer(buf, 1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var msg pullMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			// Best effort - skip malformed lines, don't fail the pull
			continue
		}

		// Docker reports pull failures as in-band error lines over HTTP 200.
		if msg.Error != nil {
			return fmt.Errorf("pull error for %s: %s", imageName, msg.Error.Message)
		}

		// Call progress callback (best effort, ignore panics)
		if onProgress != nil {
			progress := PullProgress{
				ID:       msg.ID,
				Status:   msg.Status,
				Progress: msg.ProgressMessage,
			}
			if msg.Progress != nil {
				progress.ProgressDetail.Current = msg.Progress.Current
				progress.ProgressDetail.Total = msg.Progress.Total
			}
			func() {
				defer func() { recover() }()
				onProgress(progress)
			}()
		}
	}

	// Scanner error doesn't fail the pull - image may already be pulled
	if err := scanner.Err(); err != nil {
		c.log.WithError(err).Debug("Scanner error during image pull (non-fatal)")
	}

	return nil
}

// CreateContainer creates a new container
func (c *Client) CreateContainer(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, name string) (string, error) {
	resp, err := c.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: config, HostConfig: hostConfig, Name: name})
	if err != nil {
		return "", fmt.Errorf("failed to create container: %w", err)
	}
	return resp.ID, nil
}

// RenameContainer renames a container
func (c *Client) RenameContainer(ctx context.Context, containerID, newName string) error {
	if _, err := c.cli.ContainerRename(ctx, containerID, client.ContainerRenameOptions{NewName: newName}); err != nil {
		return fmt.Errorf("failed to rename container: %w", err)
	}
	return nil
}

// ConnectNetwork connects a container to a network with endpoint configuration.
// Used for multi-network containers since Docker only allows one network at creation.
func (c *Client) ConnectNetwork(
	ctx context.Context,
	containerID string,
	networkID string,
	endpointConfig *network.EndpointSettings,
) error {
	_, err := c.cli.NetworkConnect(ctx, networkID, client.NetworkConnectOptions{Container: containerID, EndpointConfig: endpointConfig})
	return err
}

// IsPodman returns true if connected to Podman instead of Docker.
// Result is cached after first detection for efficiency.
func (c *Client) IsPodman(ctx context.Context) (bool, error) {
	c.podmanMu.Lock()
	defer c.podmanMu.Unlock()

	// Return cached result if available
	if c.isPodmanCache != nil {
		return *c.isPodmanCache, nil
	}

	infoResult, err := c.cli.Info(ctx, client.InfoOptions{})

	info := infoResult.Info
	if err != nil {
		return false, fmt.Errorf("failed to get Docker info: %w", err)
	}

	isPodman := false

	// Check multiple indicators for reliability:
	// 1. Operating system contains "podman"
	osLower := strings.ToLower(info.OperatingSystem)
	if strings.Contains(osLower, "podman") {
		isPodman = true
	}

	// 2. Server version components contain "podman"
	if !isPodman {
		version, err := c.cli.ServerVersion(ctx, client.ServerVersionOptions{})
		if err == nil {
			for _, comp := range version.Components {
				if strings.ToLower(comp.Name) == "podman" {
					isPodman = true
					break
				}
			}
		}
	}

	// Cache the result
	c.isPodmanCache = &isPodman
	return isPodman, nil
}

// GetContainerByName finds a container by name and returns its ID.
// Returns empty string if not found.
func (c *Client) GetContainerByName(ctx context.Context, name string) (string, error) {
	// Remove leading slash if present
	name = stripContainerNamePrefix(name)

	containers, err := c.cli.ContainerList(ctx, client.ContainerListOptions{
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

// ListAllContainers returns all containers (running and stopped).
func (c *Client) ListAllContainers(ctx context.Context) ([]container.Summary, error) {
	result, err := c.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	return result.Items, err
}

// CreateContainerWithNetwork creates a new container with full network configuration.
// networkConfig can be nil for containers using default bridge networking.
func (c *Client) CreateContainerWithNetwork(
	ctx context.Context,
	config *container.Config,
	hostConfig *container.HostConfig,
	networkConfig *network.NetworkingConfig,
	name string,
) (string, error) {
	resp, err := c.cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: config, HostConfig: hostConfig, NetworkingConfig: networkConfig, Name: name})
	if err != nil {
		return "", fmt.Errorf("failed to create container: %w", err)
	}
	return resp.ID, nil
}

// GetAPIVersion returns the Docker API version string (e.g., "1.44").
// Result is cached after first call for efficiency.
func (c *Client) GetAPIVersion(ctx context.Context) (string, error) {
	c.apiVersionMu.Lock()
	defer c.apiVersionMu.Unlock()

	// Return cached result if available
	if c.apiVersionCache != "" {
		return c.apiVersionCache, nil
	}

	version, err := c.cli.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get server version: %w", err)
	}

	c.apiVersionCache = version.APIVersion
	return c.apiVersionCache, nil
}

// SupportsNetworkingConfig returns true if the Docker API supports
// networking_config at container creation (API >= 1.44).
// This determines whether static IPs can be set at creation or require
// manual network connection post-creation.
func (c *Client) SupportsNetworkingConfig(ctx context.Context) (bool, error) {
	apiVersion, err := c.GetAPIVersion(ctx)
	if err != nil {
		return false, err
	}

	// Parse version string (e.g., "1.44" -> major=1, minor=44)
	parts := strings.Split(apiVersion, ".")
	if len(parts) < 2 {
		return false, fmt.Errorf("invalid API version format: %s", apiVersion)
	}

	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false, fmt.Errorf("invalid major version: %s", parts[0])
	}

	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return false, fmt.Errorf("invalid minor version: %s", parts[1])
	}

	// API >= 1.44 supports networking_config at creation
	if major > 1 || (major == 1 && minor >= 44) {
		return true, nil
	}

	return false, nil
}

// parseContainerIDFromCgroup extracts container ID from /proc/self/cgroup
func parseContainerIDFromCgroup(data string) string {
	// Handles multiple cgroup formats (v1 and v2)
	// Example formats:
	// cgroup v1: 12:cpu,cpuacct:/docker/abc123...
	// cgroup v2: 0::/docker/abc123...
	// systemd:   0::/system.slice/docker-abc123.scope
	// podman:    0::/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-abc123.scope

	lines := strings.Split(data, "\n")
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}

		// Method 1: Try /docker/ prefix (cgroup v1/v2)
		dockerIdx := strings.Index(line, "/docker/")
		if dockerIdx != -1 {
			idStart := dockerIdx + len("/docker/")
			if idStart < len(line) {
				// Extract container ID until next slash or end
				idEnd := idStart
				for idEnd < len(line) && line[idEnd] != '/' && line[idEnd] != '\n' {
					idEnd++
				}
				if idEnd > idStart {
					return line[idStart:idEnd]
				}
			}
		}

		// Method 2: Try docker-<id>.scope pattern (systemd cgroup v2)
		scopeIdx := strings.Index(line, "docker-")
		if scopeIdx != -1 {
			idStart := scopeIdx + len("docker-")
			if idStart < len(line) {
				// Extract container ID until .scope
				idEnd := idStart
				for idEnd < len(line) && line[idEnd] != '.' && line[idEnd] != '\n' {
					idEnd++
				}
				// Verify it ends with .scope
				if idEnd > idStart && idEnd+6 <= len(line) {
					if line[idEnd:idEnd+6] == ".scope" {
						return line[idStart:idEnd]
					}
				}
			}
		}

		// Method 3: Try /libpod-<id>.scope pattern (Podman)
		podmanIdx := strings.Index(line, "/libpod-")
		if podmanIdx != -1 {
			idStart := podmanIdx + len("/libpod-")
			if idStart < len(line) {
				idEnd := idStart
				for idEnd < len(line) && line[idEnd] != '.' && line[idEnd] != '\n' {
					idEnd++
				}
				if idEnd > idStart && idEnd+6 <= len(line) {
					if line[idEnd:idEnd+6] == ".scope" {
						return line[idStart:idEnd]
					}
				}
			}
		}
	}

	return ""
}

// normalizeImageID converts a Docker image ID to 12-char short format.
// Handles both "sha256:abc123..." and "abc123..." formats.
func normalizeImageID(id string) string {
	if strings.HasPrefix(id, "sha256:") {
		id = id[7:]
	}
	if len(id) > 12 {
		id = id[:12]
	}
	return id
}

// ExecConfig contains configuration for creating an exec instance
type ExecConfig struct {
	Cmd          []string // Command to execute
	AttachStdin  bool
	AttachStdout bool
	AttachStderr bool
	Tty          bool
	Env          []string // Environment variables
}

// ExecCreateResponse contains the exec ID
type ExecCreateResponse struct {
	ID string
}

// ExecCreate creates an exec instance for a container
func (c *Client) ExecCreate(ctx context.Context, containerID string, config ExecConfig) (*ExecCreateResponse, error) {
	execConfig := client.ExecCreateOptions{
		Cmd:          config.Cmd,
		AttachStdin:  config.AttachStdin,
		AttachStdout: config.AttachStdout,
		AttachStderr: config.AttachStderr,
		TTY:          config.Tty,
		Env:          config.Env,
	}

	resp, err := c.cli.ExecCreate(ctx, containerID, execConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create exec: %w", err)
	}

	return &ExecCreateResponse{ID: resp.ID}, nil
}

// ExecAttach attaches to an exec instance and returns a hijacked connection
func (c *Client) ExecAttach(ctx context.Context, execID string, tty bool) (client.HijackedResponse, error) {
	result, err := c.cli.ExecAttach(ctx, execID, client.ExecAttachOptions{TTY: tty})
	return result.HijackedResponse, err
}

// ExecResize resizes the TTY of an exec instance
func (c *Client) ExecResize(ctx context.Context, execID string, height, width uint) error {
	_, err := c.cli.ExecResize(ctx, execID, client.ExecResizeOptions{
		Height: height,
		Width:  width,
	})
	return err
}

// ContainerRef represents a minimal container reference for linking
type ContainerRef struct {
	ID   string `json:"id"`   // 12-char short ID
	Name string `json:"name"` // Container name
}

// ImageInfo represents image information for the Images tab
type ImageInfo struct {
	ID             string         `json:"id"`              // 12-char short ID
	Tags           []string       `json:"tags"`            // Image tags (e.g., ["nginx:latest"])
	Size           int64          `json:"size"`            // Size in bytes
	Created        string         `json:"created"`         // ISO timestamp with Z suffix
	InUse          bool           `json:"in_use"`          // Whether any container uses this image
	ContainerCount int            `json:"container_count"` // Number of containers using this image
	Containers     []ContainerRef `json:"containers"`      // List of containers using this image
	Dangling       bool           `json:"dangling"`        // True if image has no tags
}

// ImagePruneResult represents the result of pruning images
type ImagePruneResult struct {
	RemovedCount    int   `json:"removed_count"`
	SpaceReclaimed  int64 `json:"space_reclaimed"`
}

// ListImages returns all images with usage information
func (c *Client) ListImages(ctx context.Context) ([]ImageInfo, error) {
	// Get all images
	images, err := c.cli.ImageList(ctx, client.ImageListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("failed to list images: %w", err)
	}

	// Get all containers to determine image usage
	containers, err := c.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	// Build image usage map: image_id (12 chars) -> list of container refs
	imageUsage := make(map[string][]ContainerRef)
	for _, ctr := range containers.Items {
		imageID := normalizeImageID(ctr.ImageID)
		imageUsage[imageID] = append(imageUsage[imageID], ContainerRef{
			ID:   ctr.ID[:12],
			Name: stripContainerNamePrefix(ctr.Names[0]),
		})
	}

	// Build result
	result := make([]ImageInfo, 0, len(images.Items))
	for _, img := range images.Items {
		shortID := normalizeImageID(img.ID)
		containerRefs := imageUsage[shortID]
		if containerRefs == nil {
			containerRefs = []ContainerRef{}
		}

		// Format created timestamp with Z suffix for frontend
		created := time.Unix(img.Created, 0).UTC().Format("2006-01-02T15:04:05Z")

		// Handle tags - ensure non-nil slice
		tags := img.RepoTags
		if tags == nil {
			tags = []string{}
		}

		result = append(result, ImageInfo{
			ID:             shortID,
			Tags:           tags,
			Size:           img.Size,
			Created:        created,
			InUse:          len(containerRefs) > 0,
			ContainerCount: len(containerRefs),
			Containers:     containerRefs,
			Dangling:       len(tags) == 0,
		})
	}

	return result, nil
}

// RemoveImage removes a Docker image
func (c *Client) RemoveImage(ctx context.Context, imageID string, force bool) error {
	_, err := c.cli.ImageRemove(ctx, imageID, client.ImageRemoveOptions{
		Force:         force,
		PruneChildren: true,
	})
	if err != nil {
		return fmt.Errorf("failed to remove image: %w", err)
	}
	return nil
}

// PruneImages removes all unused images
func (c *Client) PruneImages(ctx context.Context) (*ImagePruneResult, error) {
	// Use filters to prune ALL unused images (not just dangling)
	pruned, err := c.cli.ImagePrune(ctx, client.ImagePruneOptions{Filters: make(client.Filters).Add("dangling", "false")})
	report := pruned.Report
	if err != nil {
		return nil, fmt.Errorf("failed to prune images: %w", err)
	}

	// Count actual image deletions (not layer deletions)
	removedCount := 0
	for _, deleted := range report.ImagesDeleted {
		if deleted.Deleted != "" {
			removedCount++
		}
	}

	return &ImagePruneResult{
		RemovedCount:   removedCount,
		SpaceReclaimed: safeUint64ToInt64(report.SpaceReclaimed),
	}, nil
}

// safeUint64ToInt64 converts uint64 to int64, clamping at math.MaxInt64 to prevent overflow.
func safeUint64ToInt64(v uint64) int64 {
	if v > uint64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(v)
}

// truncateID truncates an ID to 12 characters (Docker short ID format).
// Safe to call with IDs of any length.
func truncateID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// stripContainerNamePrefix removes the leading "/" from Docker container names.
// Docker API returns container names with a "/" prefix (e.g., "/mycontainer").
func stripContainerNamePrefix(name string) string {
	if len(name) > 0 && name[0] == '/' {
		return name[1:]
	}
	return name
}

// NetworkContainerInfo represents a container connected to a network
type NetworkContainerInfo struct {
	ID   string `json:"id"`   // 12-char short container ID
	Name string `json:"name"` // Container name
}

// NetworkInfo represents a Docker network with connected container info
type NetworkInfo struct {
	ID             string                 `json:"id"`              // 12-char short ID
	Name           string                 `json:"name"`            // Network name
	Driver         string                 `json:"driver"`          // Network driver (bridge, overlay, etc.)
	Scope          string                 `json:"scope"`           // Network scope (local, swarm, global)
	Created        string                 `json:"created"`         // ISO timestamp with Z suffix
	Internal       bool                   `json:"internal"`        // Whether network is internal
	Subnet         string                 `json:"subnet"`          // IPAM subnet (e.g., "172.17.0.0/16")
	Containers     []NetworkContainerInfo `json:"containers"`      // Connected containers
	ContainerCount int                    `json:"container_count"` // Number of connected containers
	IsBuiltin      bool                   `json:"is_builtin"`      // True for bridge, host, none
}

// builtinNetworks contains the names of Docker's built-in networks
var builtinNetworks = map[string]bool{
	"bridge": true,
	"host":   true,
	"none":   true,
}

// networkInfoFromInspect maps a Docker network inspect/summary into NetworkInfo.
// Shared by ListNetworks and CreateNetwork; network.Summary aliases network.Inspect.
func networkInfoFromInspect(n network.Inspect) NetworkInfo {
	created := n.Created.UTC().Format("2006-01-02T15:04:05Z")

	containers := make([]NetworkContainerInfo, 0, len(n.Containers))
	for containerID, endpoint := range n.Containers {
		containers = append(containers, NetworkContainerInfo{
			ID:   truncateID(containerID),
			Name: stripContainerNamePrefix(endpoint.Name),
		})
	}

	subnet := ""
	if len(n.IPAM.Config) > 0 && n.IPAM.Config[0].Subnet.IsValid() {
		subnet = n.IPAM.Config[0].Subnet.String()
	}

	return NetworkInfo{
		ID:             truncateID(n.ID),
		Name:           n.Name,
		Driver:         n.Driver,
		Scope:          n.Scope,
		Created:        created,
		Internal:       n.Internal,
		Subnet:         subnet,
		Containers:     containers,
		ContainerCount: len(containers),
		IsBuiltin:      builtinNetworks[n.Name],
	}
}

// buildCreateNetworkOptions maps the backend fields to Docker create options:
// empty driver -> bridge; empty subnet -> no IPAM block (Docker auto-assigns).
func buildCreateNetworkOptions(driver, subnet, gateway string, internal bool) (client.NetworkCreateOptions, error) {
	if driver == "" {
		driver = "bridge"
	}

	opts := client.NetworkCreateOptions{
		Driver:   driver,
		Internal: internal,
	}

	if subnet != "" {
		prefix, err := netip.ParsePrefix(subnet)
		if err != nil {
			return opts, fmt.Errorf("invalid subnet %q: %w", subnet, err)
		}
		ipamConfig := network.IPAMConfig{Subnet: prefix}
		if gateway != "" {
			addr, err := netip.ParseAddr(gateway)
			if err != nil {
				return opts, fmt.Errorf("invalid gateway %q: %w", gateway, err)
			}
			ipamConfig.Gateway = addr
		}
		opts.IPAM = &network.IPAM{
			Config: []network.IPAMConfig{ipamConfig},
		}
	}

	return opts, nil
}

// ListNetworks returns all networks with connected container info
func (c *Client) ListNetworks(ctx context.Context) ([]NetworkInfo, error) {
	networks, err := c.cli.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list networks: %w", err)
	}

	result := make([]NetworkInfo, 0, len(networks.Items))
	for _, net := range networks.Items {
		// NetworkList doesn't populate Containers - inspect to get them.
		// On inspect failure, fall back to the (container-less) summary data.
		inspected, err := c.cli.NetworkInspect(ctx, net.ID, client.NetworkInspectOptions{})
		if err != nil {
			c.log.WithError(err).Warnf("Failed to inspect network %s, using summary data", net.Name)
			result = append(result, networkInfoFromInspect(network.Inspect{Network: net.Network}))
			continue
		}
		result = append(result, networkInfoFromInspect(inspected.Network))
	}

	return result, nil
}

// DeleteNetwork removes a Docker network
func (c *Client) DeleteNetwork(ctx context.Context, networkID string, force bool) error {
	// Get network to check if it's built-in and get name for error messages
	inspected, err := c.cli.NetworkInspect(ctx, networkID, client.NetworkInspectOptions{})
	if err != nil {
		return fmt.Errorf("failed to inspect network: %w", err)
	}
	net := inspected.Network

	// Check if it's a built-in network
	if builtinNetworks[net.Name] {
		return fmt.Errorf("cannot delete built-in network '%s'", net.Name)
	}

	// Check for connected containers
	if len(net.Containers) > 0 && !force {
		return fmt.Errorf("network has %d connected container(s), use force to disconnect and delete", len(net.Containers))
	}

	// If force is true and there are connected containers, disconnect them first
	if len(net.Containers) > 0 && force {
		for containerID := range net.Containers {
			if _, err := c.cli.NetworkDisconnect(ctx, networkID, client.NetworkDisconnectOptions{Container: containerID, Force: true}); err != nil {
				c.log.WithError(err).Warnf("Failed to disconnect container %s from network %s", truncateID(containerID), net.Name)
			}
		}
	}

	// Remove the network
	if _, err := c.cli.NetworkRemove(ctx, networkID, client.NetworkRemoveOptions{}); err != nil {
		return fmt.Errorf("failed to remove network: %w", err)
	}

	return nil
}

// CreateNetwork creates a network and returns it in the same shape as ListNetworks.
func (c *Client) CreateNetwork(ctx context.Context, name, driver, subnet, gateway string, internal bool) (*NetworkInfo, error) {
	if name == "" {
		return nil, fmt.Errorf("network name is required")
	}

	opts, err := buildCreateNetworkOptions(driver, subnet, gateway, internal)
	if err != nil {
		return nil, fmt.Errorf("failed to create network: %w", err)
	}

	resp, err := c.cli.NetworkCreate(ctx, name, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create network: %w", err)
	}

	// NetworkCreate returns only an ID; inspect for the full shape.
	inspected, err := c.cli.NetworkInspect(ctx, resp.ID, client.NetworkInspectOptions{})
	if err != nil {
		// Created successfully; don't fail the operation on a late inspect error.
		c.log.WithError(err).Warnf("Created network %s but failed to inspect it", name)
		return &NetworkInfo{
			ID:         truncateID(resp.ID),
			Name:       name,
			Driver:     opts.Driver,
			Scope:      "local",
			Containers: []NetworkContainerInfo{}, // non-nil so JSON is [] not null
		}, nil
	}

	info := networkInfoFromInspect(inspected.Network)
	return &info, nil
}

// NetworkPruneResult contains the result of a network prune operation
type NetworkPruneResult struct {
	RemovedCount    int      `json:"removed_count"`
	NetworksRemoved []string `json:"networks_removed"`
}

// PruneNetworks removes all unused networks
func (c *Client) PruneNetworks(ctx context.Context) (*NetworkPruneResult, error) {
	pruned, err := c.cli.NetworkPrune(ctx, client.NetworkPruneOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to prune networks: %w", err)
	}
	report := pruned.Report

	networksRemoved := report.NetworksDeleted
	if networksRemoved == nil {
		networksRemoved = []string{}
	}

	return &NetworkPruneResult{
		RemovedCount:    len(networksRemoved),
		NetworksRemoved: networksRemoved,
	}, nil
}

// ==================== Volume Operations ====================

// VolumeContainerInfo represents a container using a volume
type VolumeContainerInfo struct {
	ID   string `json:"id"`   // 12-char short container ID
	Name string `json:"name"` // Container name
}

// VolumeInfo represents a Docker volume with usage information
type VolumeInfo struct {
	Name           string                `json:"name"`            // Volume name
	Driver         string                `json:"driver"`          // Volume driver (local, etc.)
	Mountpoint     string                `json:"mountpoint"`      // Mount point on host
	Created        string                `json:"created"`         // ISO timestamp with Z suffix
	Containers     []VolumeContainerInfo `json:"containers"`      // Containers using this volume
	ContainerCount int                   `json:"container_count"` // Number of containers using this volume
	InUse          bool                  `json:"in_use"`          // Whether any container uses this volume
}

// ListVolumes returns all volumes with usage information
func (c *Client) ListVolumes(ctx context.Context) ([]VolumeInfo, error) {
	// Get all volumes
	volumeListBody, err := c.cli.VolumeList(ctx, client.VolumeListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list volumes: %w", err)
	}

	// Get all containers to determine volume usage
	containers, err := c.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	// Build volume usage map: volume_name -> list of container refs
	volumeUsage := make(map[string][]VolumeContainerInfo)
	for _, ctr := range containers.Items {
		for _, mount := range ctr.Mounts {
			if mount.Type == "volume" && mount.Name != "" {
				volumeUsage[mount.Name] = append(volumeUsage[mount.Name], VolumeContainerInfo{
					ID:   ctr.ID[:12],
					Name: stripContainerNamePrefix(ctr.Names[0]),
				})
			}
		}
	}

	// Build result
	result := make([]VolumeInfo, 0, len(volumeListBody.Items))
	for _, vol := range volumeListBody.Items {
		containerRefs := volumeUsage[vol.Name]
		if containerRefs == nil {
			containerRefs = []VolumeContainerInfo{}
		}

		// Format created timestamp with Z suffix for frontend
		created := ""
		if vol.CreatedAt != "" {
			if t, err := time.Parse(time.RFC3339, vol.CreatedAt); err == nil {
				created = t.UTC().Format("2006-01-02T15:04:05Z")
			} else {
				created = vol.CreatedAt // Fallback to original if parsing fails
			}
		}

		result = append(result, VolumeInfo{
			Name:           vol.Name,
			Driver:         vol.Driver,
			Mountpoint:     vol.Mountpoint,
			Created:        created,
			Containers:     containerRefs,
			ContainerCount: len(containerRefs),
			InUse:          len(containerRefs) > 0,
		})
	}

	return result, nil
}

// DeleteVolume removes a Docker volume
func (c *Client) DeleteVolume(ctx context.Context, volumeName string, force bool) error {
	if volumeName == "" {
		return fmt.Errorf("volume name cannot be empty")
	}
	_, err := c.cli.VolumeRemove(ctx, volumeName, client.VolumeRemoveOptions{Force: force})
	if err != nil {
		return fmt.Errorf("failed to delete volume: %w", err)
	}
	return nil
}

// VolumePruneResult contains the result of a volume prune operation
type VolumePruneResult struct {
	RemovedCount   int      `json:"removed_count"`
	SpaceReclaimed int64    `json:"space_reclaimed"`
	VolumesRemoved []string `json:"volumes_removed"`
}

// PruneVolumes removes all unused volumes (including named volumes)
func (c *Client) PruneVolumes(ctx context.Context) (*VolumePruneResult, error) {
	// Use "all=true" filter to prune ALL unused volumes, not just anonymous ones
	pruneFilters := make(client.Filters)
	pruneFilters.Add("all", "true")

	pruned, err := c.cli.VolumePrune(ctx, client.VolumePruneOptions{Filters: pruneFilters})
	if err != nil {
		return nil, fmt.Errorf("failed to prune volumes: %w", err)
	}
	report := pruned.Report

	volumesRemoved := report.VolumesDeleted
	if volumesRemoved == nil {
		volumesRemoved = []string{}
	}

	return &VolumePruneResult{
		RemovedCount:   len(volumesRemoved),
		SpaceReclaimed: safeUint64ToInt64(report.SpaceReclaimed),
		VolumesRemoved: volumesRemoved,
	}, nil
}
