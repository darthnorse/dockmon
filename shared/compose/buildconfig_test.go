package compose

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/docker/cli/cli/config/configfile"
	clitypes "github.com/docker/cli/cli/config/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildWithCLIConfig_ChildProcessesSeeTheDeployConfig(t *testing.T) {
	ambient := writeDockerConfig(t, `{}`)
	cfg := configfile.New("")
	cfg.CredentialHelpers = map[string]string{"ecr.example": "ecr-login"}
	cfg.AuthConfigs = map[string]clitypes.AuthConfig{
		privateRegistry: {Username: "u", Password: "p", ServerAddress: privateRegistry},
	}

	var dir string
	err := buildWithCLIConfig(cfg, func() error {
		dir = os.Getenv("DOCKER_CONFIG")
		require.NotEqual(t, ambient, dir)

		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		info, err = os.Stat(filepath.Join(dir, "config.json"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

		out, err := exec.Command("sh", "-c", `cat "$DOCKER_CONFIG/config.json"`).Output()
		require.NoError(t, err)
		seen := configfile.New("")
		require.NoError(t, seen.LoadFromReader(bytes.NewReader(out)))
		auth, err := seen.GetAuthConfig(privateRegistry)
		require.NoError(t, err)
		assert.Equal(t, "u", auth.Username)
		assert.Equal(t, "p", auth.Password)
		assert.Equal(t, "ecr-login", seen.CredentialHelpers["ecr.example"])
		return nil
	})
	require.NoError(t, err)

	assert.Equal(t, ambient, os.Getenv("DOCKER_CONFIG"))
	_, err = os.Stat(dir)
	assert.True(t, os.IsNotExist(err), "the build config must be removed, stat err: %v", err)
	assert.Equal(t, "u", cfg.AuthConfigs[privateRegistry].Username, "the in-memory config is left intact")
}

func TestBuildWithCLIConfig_RestoresOnFailure(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "")
	require.NoError(t, os.Unsetenv("DOCKER_CONFIG"))
	boom := errors.New("build failed")

	var dir string
	err := buildWithCLIConfig(configfile.New(""), func() error {
		dir = os.Getenv("DOCKER_CONFIG")
		return boom
	})

	require.ErrorIs(t, err, boom)
	_, set := os.LookupEnv("DOCKER_CONFIG")
	assert.False(t, set, "an unset DOCKER_CONFIG stays unset")
	_, err = os.Stat(dir)
	assert.True(t, os.IsNotExist(err))
}
