// Package update provides container update functionality shared between
// the compose-service (for local/mTLS hosts) and the agent (for agent-based hosts).
//
// This consolidates the duplicated update logic that was previously in both:
// - backend/updates/docker_executor.py (Python)
// - agent/internal/handlers/update.go (Go)
package update

import (
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

// UpdateRequest contains all parameters for a container update.
type UpdateRequest struct {
	ContainerID   string        `json:"container_id"`
	NewImage      string        `json:"new_image"`
	StopTimeout   int           `json:"stop_timeout,omitempty"`   // Default: 30s
	HealthTimeout int           `json:"health_timeout,omitempty"` // Default: 120s
	RegistryAuth  *RegistryAuth `json:"registry_auth,omitempty"`  // Optional registry credentials
}

// RegistryAuth contains credentials for authenticating with a Docker registry.
type RegistryAuth struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// UpdateResult contains the outcome of an update operation.
type UpdateResult struct {
	Success          bool     `json:"success"`
	OldContainerID   string   `json:"old_container_id"`
	NewContainerID   string   `json:"new_container_id"`
	ContainerName    string   `json:"container_name"`
	RolledBack       bool     `json:"rolled_back,omitempty"`
	FailedDependents []string `json:"failed_dependents,omitempty"`
	Error            string   `json:"error,omitempty"`
}

// ProgressEvent represents an update progress event for streaming.
type ProgressEvent struct {
	Stage    string `json:"stage"`
	Message  string `json:"message"`
	Progress int    `json:"progress,omitempty"` // 0-100 for stages that support it
}

// LayerProgress represents progress for a single image layer during pull.
type LayerProgress struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Current int64  `json:"current"`
	Total   int64  `json:"total"`
	Percent int    `json:"percent"`
}

// PullProgressEvent contains detailed layer progress during image pull.
type PullProgressEvent struct {
	ContainerID     string           `json:"container_id"`
	OverallProgress int              `json:"overall_progress"` // 0-100
	Layers          []*LayerProgress `json:"layers"`
	TotalLayers     int              `json:"total_layers"`
	RemainingLayers int              `json:"remaining_layers"` // Layers not sent (truncated for network efficiency)
	Summary         string           `json:"summary"`
	SpeedMbps       float64          `json:"speed_mbps,omitempty"`
}

// Update stage constants (aligned with Python backend for compatibility).
const (
	StagePulling     = "pulling"
	StageConfiguring = "configuring"
	StageBackup      = "backup"
	StageCreating    = "creating"
	StageStarting    = "starting"
	StageHealthCheck = "health_check"
	StageDependents  = "dependents"
	StageCleanup     = "cleanup"
	StageCompleted   = "completed"
	StageFailed      = "failed"
	StageRollback    = "rollback"
)

// ExtractedConfig holds the extracted container configuration for recreation.
type ExtractedConfig struct {
	Config           *container.Config
	HostConfig       *container.HostConfig
	NetworkingConfig *network.NetworkingConfig
	PrimaryAttach    PrimaryAttach
	AdditionalNets   map[string]*network.EndpointSettings
	// ModeNetwork is the attached network NetworkMode names, by its key in inspect ("bridge" for
	// the default bridge), or "" when NetworkMode names no attached network.
	ModeNetwork   string
	ContainerName string
	// MacAddress is the MAC configured on the old container, nil when Docker assigned it.
	MacAddress network.HardwareAddr
}

// PrimaryAttach says when NetworkingConfig's single endpoint may be attached to the new container.
type PrimaryAttach int

const (
	// PrimaryAttachByAPI sends the endpoint at create on API >= 1.44 and connects it after
	// create on older APIs.
	PrimaryAttachByAPI PrimaryAttach = iota
	// PrimaryAttachAtCreate is for the network NetworkMode names. Docker attaches it at create, so
	// its endpoint must go with the create request on every API: a later connect is a silent no-op.
	PrimaryAttachAtCreate
	// PrimaryAttachAfterCreate is for a container on the default bridge: a create-time endpoint
	// for a custom network would replace the bridge, so it is connected after create.
	PrimaryAttachAfterCreate
)

// DependentContainer holds info about a container that depends on another
// via network_mode: container:X
type DependentContainer struct {
	Container      container.InspectResponse
	Name           string
	ID             string
	Image          string
	OldNetworkMode string
}

// ProgressCallback is called during update to report progress.
type ProgressCallback func(event ProgressEvent)

// PullProgressCallback is called during image pull to report layer progress.
type PullProgressCallback func(event PullProgressEvent)

// UpdaterOptions configures the Updater behavior.
type UpdaterOptions struct {
	// OnProgress is called for stage progress updates
	OnProgress ProgressCallback
	// OnPullProgress is called for detailed pull layer progress
	OnPullProgress PullProgressCallback
	// IsPodman indicates if the Docker daemon is actually Podman
	IsPodman bool
	// SupportsNetworkingConfig indicates API >= 1.44, which accepts several endpoints at creation
	SupportsNetworkingConfig bool
}
