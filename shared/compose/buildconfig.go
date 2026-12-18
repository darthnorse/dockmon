package compose

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/docker/cli/cli/config/configfile"
)

// buildMu serializes builds: the build config reaches bake only through the process environment.
var buildMu sync.Mutex

// buildWithCLIConfig runs build with DOCKER_CONFIG naming a private copy of cfg. compose builds
// through the buildx bake plugin, a child process that inherits os.Environ and reads registry
// credentials from $DOCKER_CONFIG/config.json, not from the in-memory config that holds the
// deploy's credentials. The copy exists only while build runs.
func buildWithCLIConfig(cfg *configfile.ConfigFile, build func() error) error {
	buildMu.Lock()
	defer buildMu.Unlock()

	dir, err := os.MkdirTemp("", "dockmon-build-config-")
	if err != nil {
		return fmt.Errorf("create build config dir: %w", err)
	}
	defer os.RemoveAll(dir)

	f, err := os.OpenFile(filepath.Join(dir, "config.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create build config: %w", err)
	}
	if err := cfg.SaveToWriter(f); err != nil {
		f.Close()
		return fmt.Errorf("write build config: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write build config: %w", err)
	}

	prev, wasSet := os.LookupEnv("DOCKER_CONFIG")
	if err := os.Setenv("DOCKER_CONFIG", dir); err != nil {
		return err
	}
	defer func() {
		if wasSet {
			os.Setenv("DOCKER_CONFIG", prev)
		} else {
			os.Unsetenv("DOCKER_CONFIG")
		}
	}()

	return build()
}
