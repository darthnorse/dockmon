package update

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	sharedDocker "github.com/darthnorse/dockmon-shared/docker"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	"github.com/sirupsen/logrus"
)

// ExtractConfig extracts container configuration for recreation with a new image.
//
// SHALLOW COPY SAFETY NOTE:
// Go struct copy creates a shallow copy where pointer fields point to the same
// underlying data. This is SAFE because:
// 1. We do NOT modify the original config after copying
// 2. The original container is being destroyed anyway
// 3. We only REPLACE pointer fields, never mutate their contents
func ExtractConfig(
	ctx context.Context,
	cli *client.Client,
	log *logrus.Logger,
	inspect *container.InspectResponse,
	mac network.HardwareAddr,
	newImage string,
	oldImageLabels map[string]string,
	newImageLabels map[string]string,
	oldImageEnv []string,
	isPodman bool,
) (*ExtractedConfig, error) {

	// STRUCT COPY - preserves ALL fields including DeviceRequests, Healthcheck, Tmpfs, etc.
	newConfig := *inspect.Config
	newConfig.Image = newImage
	// Docker names a container without --hostname after its short ID; the new one gets its own.
	if len(inspect.ID) >= 12 && newConfig.Hostname == inspect.ID[:12] {
		newConfig.Hostname = ""
	}

	// STRUCT COPY - preserves ALL fields including DeviceRequests, Resources, etc.
	newHostConfig := *inspect.HostConfig

	// Apply Podman compatibility fixes
	if isPodman {
		applyPodmanFixes(log, &newHostConfig)
	}

	// Handle container:X network mode
	// When sharing another container's network namespace, this container cannot have:
	// - Hostname/Domainname/MacAddress (network identity belongs to parent)
	// - PortBindings/ExposedPorts (ports are managed by parent container)
	// Docker API 1.47+ rejects containers with both network_mode:container:X and port bindings
	networkMode := string(newHostConfig.NetworkMode)
	if strings.HasPrefix(networkMode, "container:") {
		newConfig.Hostname = ""
		newConfig.Domainname = ""
		mac = nil
		newConfig.ExposedPorts = nil
		newHostConfig.PortBindings = nil
		log.Debug("Cleared Hostname/Domainname/MacAddress/Ports for container: network mode")
	}

	// Resolve NetworkMode container:ID -> container:name
	if err := resolveNetworkMode(ctx, cli, log, &newHostConfig); err != nil {
		log.WithError(err).Warn("Failed to resolve NetworkMode, using as-is")
	}

	// Extract user-added labels (filter out old image labels)
	userLabels := ExtractUserLabels(log, newConfig.Labels, oldImageLabels)
	newConfig.Labels = userLabels

	// Extract user-added/modified env vars (filter out old image ENV defaults).
	// Without this, env vars inherited from the old image become per-container
	// overrides that shadow the new image's ENV directives.
	newConfig.Env = ExtractUserEnv(log, newConfig.Env, oldImageEnv)

	primaryNetConfig, additionalNetworks, primaryAttach, modeNetwork := extractNetworkConfig(log, inspect, isPodman)

	containerName := strings.TrimPrefix(inspect.Name, "/")

	return &ExtractedConfig{
		Config:           &newConfig,
		HostConfig:       &newHostConfig,
		NetworkingConfig: primaryNetConfig,
		PrimaryAttach:    primaryAttach,
		AdditionalNets:   additionalNetworks,
		ModeNetwork:      modeNetwork,
		ContainerName:    containerName,
		MacAddress:       mac,
	}, nil
}

// applyPodmanFixes modifies HostConfig for Podman compatibility.
func applyPodmanFixes(log *logrus.Logger, hostConfig *container.HostConfig) {
	// Fix 1: NanoCpus -> CpuQuota/CpuPeriod
	if hostConfig.NanoCPUs > 0 && hostConfig.CPUPeriod == 0 {
		cpuPeriod := int64(100000)
		cpuQuota := int64(float64(hostConfig.NanoCPUs) / 1e9 * float64(cpuPeriod))
		hostConfig.CPUPeriod = cpuPeriod
		hostConfig.CPUQuota = cpuQuota
		hostConfig.NanoCPUs = 0
		log.Debug("Converted NanoCpus to CpuQuota/CpuPeriod for Podman")
	}

	// Fix 2: Remove MemorySwappiness for Podman
	if hostConfig.Resources.MemorySwappiness != nil {
		hostConfig.Resources.MemorySwappiness = nil
		log.Debug("Removed MemorySwappiness for Podman compatibility")
	}
}

// resolveNetworkMode converts container:ID to container:name in NetworkMode.
func resolveNetworkMode(
	ctx context.Context,
	cli *client.Client,
	log *logrus.Logger,
	hostConfig *container.HostConfig,
) error {
	networkMode := string(hostConfig.NetworkMode)
	if !strings.HasPrefix(networkMode, "container:") {
		return nil
	}

	refID := strings.TrimPrefix(networkMode, "container:")

	refContainer, err := cli.ContainerInspect(ctx, refID, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("failed to resolve container reference %s: %w", refID, err)
	}

	refName := strings.TrimPrefix(refContainer.Container.Name, "/")
	hostConfig.NetworkMode = container.NetworkMode("container:" + refName)
	log.Debugf("Resolved NetworkMode to container:%s", refName)

	return nil
}

// ExtractUserLabels filters container labels to preserve only user-added labels.
// Removes labels that came from the OLD image so new image labels can take effect.
// Exported so the agent self-update path can reuse the same filtering logic.
func ExtractUserLabels(
	log *logrus.Logger,
	containerLabels map[string]string,
	oldImageLabels map[string]string,
) map[string]string {
	if containerLabels == nil {
		return make(map[string]string)
	}

	userLabels := make(map[string]string)
	for key, containerValue := range containerLabels {
		// Keep label if:
		// 1. It doesn't exist in old image labels (user added it), OR
		// 2. Its value differs from old image (user modified it)
		imageValue, existsInImage := oldImageLabels[key]
		if !existsInImage || containerValue != imageValue {
			userLabels[key] = containerValue
		}
	}

	log.Debugf("Label filtering: %d container - %d image defaults = %d user labels preserved",
		len(containerLabels), len(oldImageLabels), len(userLabels))

	return userLabels
}

// ExtractUserEnv filters container env vars to preserve only user-added or
// user-modified entries. Removes entries that exactly match the OLD image's
// ENV defaults so the NEW image's ENV directives can take effect on update.
//
// Docker's container inspect returns the merged effective env (image defaults
// + user-set), so without filtering, every image default becomes a per-
// container override that shadows the new image on recreate.
//
// Known trade-off: if a user explicitly sets an env var to exactly the same
// value as the old image's default (e.g. `-e APP_VERSION=v3.0.0` against an
// image whose ENV already says `APP_VERSION=v3.0.0`), we cannot distinguish
// that from inheritance and the entry is dropped. On update, the new image's
// value wins. This matches `docker compose up -d` semantics, where env vars
// not in the compose file come from the new image.
//
// Parsing: each entry is split on the FIRST '=' only via strings.Cut, so
// values containing '=' (e.g. DATABASE_URL=postgres://u:p=hash@host) are
// preserved correctly. Entries with no '=' are kept as-is defensively.
func ExtractUserEnv(
	log *logrus.Logger,
	containerEnv []string,
	oldImageEnv []string,
) []string {
	if containerEnv == nil {
		return []string{}
	}

	imageDefaults := make(map[string]string, len(oldImageEnv))
	for _, entry := range oldImageEnv {
		if key, value, ok := strings.Cut(entry, "="); ok {
			imageDefaults[key] = value
		}
	}

	userEnv := make([]string, 0, len(containerEnv))
	for _, entry := range containerEnv {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			// Malformed (no '='): keep defensively, don't crash.
			userEnv = append(userEnv, entry)
			continue
		}
		// Keep if user added (not in image) OR user modified (different value).
		if imageValue, existsInImage := imageDefaults[key]; !existsInImage || value != imageValue {
			userEnv = append(userEnv, entry)
		}
	}

	log.Debugf("Env filtering: %d container - %d image defaults = %d user env preserved",
		len(containerEnv), len(oldImageEnv), len(userEnv))

	return userEnv
}

func extractNetworkConfig(
	log *logrus.Logger,
	inspect *container.InspectResponse,
	isPodman bool,
) (*network.NetworkingConfig, map[string]*network.EndpointSettings, PrimaryAttach, string) {

	if inspect.NetworkSettings == nil || inspect.NetworkSettings.Networks == nil {
		return nil, nil, PrimaryAttachByAPI, ""
	}

	networks := inspect.NetworkSettings.Networks
	networkMode := string(inspect.HostConfig.NetworkMode)

	// Handle special network modes - no network config needed
	if strings.HasPrefix(networkMode, "container:") || networkMode == "host" || networkMode == "none" {
		return nil, nil, PrimaryAttachByAPI, ""
	}

	// Filter to custom networks only (exclude bridge, host, none)
	customNetworks := make(map[string]*network.EndpointSettings)
	for name, data := range networks {
		if name != "bridge" && name != "host" && name != "none" {
			customNetworks[name] = data
		}
	}

	aliasOf := dropNetworkIDAliases(customNetworks)

	if len(customNetworks) == 0 {
		return nil, nil, PrimaryAttachByAPI, ""
	}

	modeNetwork := networkModeNetwork(networkMode, customNetworks, aliasOf)
	endpoints := make(map[string]*network.EndpointSettings, len(customNetworks))
	for name, data := range customNetworks {
		endpoint := buildEndpointConfig(data)
		if name != modeNetwork {
			endpoint.MacAddress = keptEndpointMAC(data)
		}
		endpoints[name] = endpoint
	}

	attach := PrimaryAttachByAPI
	primaryNetwork := modeNetwork
	if primaryNetwork != "" {
		attach = PrimaryAttachAtCreate
	} else {
		onBridge := onDefaultBridge(networkMode, networks["bridge"])
		if onBridge {
			modeNetwork = "bridge"
		}
		// A plain fallback is never sent at create: on undetected Podman it could replace the
		// default network, and a mismatched endpoint can fail create for a container with a MAC.
		primaryNetwork = firstWithStaticConfig(endpoints)
		if !isPodman && onBridge {
			attach = PrimaryAttachAfterCreate
		}
	}

	var primaryNetConfig *network.NetworkingConfig
	additionalNetworks := make(map[string]*network.EndpointSettings)

	for networkName, endpointConfig := range endpoints {
		if networkName != primaryNetwork {
			additionalNetworks[networkName] = endpointConfig
			continue
		}
		if hasStaticConfig(endpointConfig) {
			primaryNetConfig = &network.NetworkingConfig{
				EndpointsConfig: map[string]*network.EndpointSettings{
					networkName: endpointConfig,
				},
			}
			log.Debugf("Primary network %s has static config (IP/aliases/links)", networkName)
		}
	}

	if len(additionalNetworks) == 0 {
		additionalNetworks = nil
	} else {
		log.Debugf("Extracted %d additional networks for post-creation connection", len(additionalNetworks))
	}

	if primaryNetConfig == nil {
		return nil, additionalNetworks, PrimaryAttachByAPI, modeNetwork
	}
	return primaryNetConfig, additionalNetworks, attach, modeNetwork
}

// createNetworkingConfig returns the endpoints to send at create. A configured MAC goes on the
// endpoint of the network NetworkMode names, which is where the daemon applied it. Below API 1.44
// the daemon reads only the top-level MAC, which the create transport fills in.
func createNetworkingConfig(ec *ExtractedConfig, primaryAtCreate bool, clientAPIVersion string) *network.NetworkingConfig {
	var sent *network.NetworkingConfig
	if primaryAtCreate {
		sent = ec.NetworkingConfig
	}
	mac := ec.MacAddress
	mode := string(ec.HostConfig.NetworkMode)
	if len(mac) == 0 || versions.LessThan(clientAPIVersion, sharedDocker.FirstAPIWithEndpointMAC) ||
		mode == "" || mode == "host" || mode == "none" || strings.HasPrefix(mode, "container:") {
		return sent
	}

	endpoints := make(map[string]*network.EndpointSettings, 1)
	if sent != nil {
		maps.Copy(endpoints, sent.EndpointsConfig)
	}
	target := mode
	if ec.ModeNetwork != "" {
		target = ec.ModeNetwork
	}
	endpoint := network.EndpointSettings{}
	if existing := endpoints[target]; existing != nil {
		endpoint = *existing
	}
	endpoint.MacAddress = mac
	endpoints[target] = &endpoint
	return &network.NetworkingConfig{EndpointsConfig: endpoints}
}

// keptEndpointMAC returns the MAC to keep on an endpoint other than NetworkMode's. Inspect does not
// say whether such a MAC was configured, so a daemon-assigned one is kept too, except the one
// Docker 25 and older derive from the IPv4 address: pinned, it would clash with the next holder of that IP.
func keptEndpointMAC(data *network.EndpointSettings) network.HardwareAddr {
	if len(data.MacAddress) == 0 {
		return nil
	}
	if data.IPAddress.Is4() {
		ip := data.IPAddress.As4()
		if bytes.Equal(data.MacAddress, []byte{0x02, 0x42, ip[0], ip[1], ip[2], ip[3]}) {
			return nil
		}
	}
	return slices.Clone(data.MacAddress)
}

// sendAllAtCreate puts every endpoint, NetworkMode's included, in the create request, as compose
// does on API >= 1.44: the daemon applies an endpoint MAC at create but ignores it on connect.
func (ec *ExtractedConfig) sendAllAtCreate() {
	endpoints := make(map[string]*network.EndpointSettings, len(ec.AdditionalNets)+2)
	if ec.NetworkingConfig != nil {
		maps.Copy(endpoints, ec.NetworkingConfig.EndpointsConfig)
	}
	maps.Copy(endpoints, ec.AdditionalNets)
	if endpoints[ec.ModeNetwork] == nil {
		endpoints[ec.ModeNetwork] = &network.EndpointSettings{}
	}
	ec.NetworkingConfig = &network.NetworkingConfig{EndpointsConfig: endpoints}
	ec.AdditionalNets = nil
	ec.PrimaryAttach = PrimaryAttachAtCreate
}

// dropEndpointMACs clears the MACs kept on endpoints for an update that connects them after
// create, where the daemon would ignore them. The top-level MacAddress stays for the legacy create.
func (ec *ExtractedConfig) dropEndpointMACs() {
	if ec.NetworkingConfig != nil {
		for _, endpoint := range ec.NetworkingConfig.EndpointsConfig {
			endpoint.MacAddress = nil
		}
	}
	for _, endpoint := range ec.AdditionalNets {
		endpoint.MacAddress = nil
	}
}

// onDefaultBridge reports whether NetworkMode is the default bridge and the container is still
// attached to it. Docker records that mode as bridge, default (Docker 24) or the bridge's ID.
func onDefaultBridge(mode string, bridge *network.EndpointSettings) bool {
	if bridge == nil {
		return false
	}
	return mode == "bridge" || mode == "default" || (bridge.NetworkID != "" && mode == bridge.NetworkID)
}

// firstWithStaticConfig returns the first network by name whose endpoint carries user config, so
// the choice of the one network whose connect failure is fatal does not depend on map order.
func firstWithStaticConfig(endpoints map[string]*network.EndpointSettings) string {
	for _, name := range slices.Sorted(maps.Keys(endpoints)) {
		if hasStaticConfig(endpoints[name]) {
			return name
		}
	}
	return ""
}

func hasStaticConfig(endpoint *network.EndpointSettings) bool {
	return endpoint.IPAMConfig != nil || len(endpoint.Aliases) > 0 || len(endpoint.Links) > 0
}

// networkModeNetwork returns the custom network that mode names, by network name, full network ID
// or a short-ID alias dropNetworkIDAliases removed, or "" when mode names none of them (bridge,
// default, or a network the container was disconnected from). No bare ID-prefix matching: a
// disconnected network with a hex name would match an unrelated attached network.
func networkModeNetwork(mode string, customNetworks map[string]*network.EndpointSettings, aliasOf map[string]string) string {
	if mode == "" {
		return ""
	}
	if name, ok := aliasOf[mode]; ok {
		return name
	}
	if _, ok := customNetworks[mode]; ok {
		return mode
	}
	for name, endpoint := range customNetworks {
		if endpoint != nil && endpoint.NetworkID == mode {
			return name
		}
	}
	return ""
}

// dropNetworkIDAliases collapses entries that list the same network twice and returns each removed
// key mapped to the key kept. Docker lists a network attached via --network <short id> under both
// the short ID and its name; keeping both makes the replacement connect the same network twice.
func dropNetworkIDAliases(networks map[string]*network.EndpointSettings) map[string]string {
	keysByID := make(map[string][]string)
	for key, endpoint := range networks {
		if endpoint != nil && endpoint.NetworkID != "" {
			keysByID[endpoint.NetworkID] = append(keysByID[endpoint.NetworkID], key)
		}
	}
	aliasOf := make(map[string]string)
	for id, keys := range keysByID {
		if len(keys) < 2 {
			continue
		}
		// Keep the key that is not an ID prefix; if every key is one (a network named like a prefix
		// of its own ID), the shortest is the name.
		keep := keys[0]
		for _, key := range keys[1:] {
			keyIsAlias, keepIsAlias := strings.HasPrefix(id, key), strings.HasPrefix(id, keep)
			if (keepIsAlias && !keyIsAlias) || (keyIsAlias == keepIsAlias && len(key) < len(keep)) {
				keep = key
			}
		}
		for _, key := range keys {
			if key != keep {
				delete(networks, key)
				aliasOf[key] = keep
			}
		}
	}
	return aliasOf
}

// buildEndpointConfig creates an EndpointSettings with user-configured values only.
func buildEndpointConfig(data *network.EndpointSettings) *network.EndpointSettings {
	endpoint := &network.EndpointSettings{}

	// Extract IPAM config (static IPs)
	if data.IPAMConfig != nil {
		ipam := &network.EndpointIPAMConfig{}
		ipam.IPv4Address = data.IPAMConfig.IPv4Address
		ipam.IPv6Address = data.IPAMConfig.IPv6Address
		if ipam.IPv4Address.IsValid() || ipam.IPv6Address.IsValid() {
			endpoint.IPAMConfig = ipam
		}
	}

	// Filter aliases - remove auto-generated short ID (12 chars)
	if len(data.Aliases) > 0 {
		var userAliases []string
		for _, alias := range data.Aliases {
			if len(alias) != 12 {
				userAliases = append(userAliases, alias)
			}
		}
		if len(userAliases) > 0 {
			endpoint.Aliases = userAliases
		}
	}

	// Preserve links
	if len(data.Links) > 0 {
		endpoint.Links = data.Links
	}

	return endpoint
}

// GetImageLabels returns the labels defined in an image.
func GetImageLabels(ctx context.Context, cli *client.Client, imageRef string) (map[string]string, error) {
	img, err := cli.ImageInspect(ctx, imageRef)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect image: %w", err)
	}

	if img.Config == nil || img.Config.Labels == nil {
		return make(map[string]string), nil
	}

	return img.Config.Labels, nil
}

// GetImageEnv returns the env vars defined in an image's ENV directives.
func GetImageEnv(ctx context.Context, cli *client.Client, imageRef string) ([]string, error) {
	img, err := cli.ImageInspect(ctx, imageRef)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect image: %w", err)
	}

	if img.Config == nil || img.Config.Env == nil {
		return []string{}, nil
	}

	return img.Config.Env, nil
}
