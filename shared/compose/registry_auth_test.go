package compose

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/distribution/reference"
	"github.com/docker/cli/cli/config"
	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/client"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	fakeDaemonAPIVersion = "1.47"
	privateRegistry      = "registry.example:5000"
	privateImage         = privateRegistry + "/app:1"
	hubImage             = "alpine:3.20"
	testHelperName       = "dockmontest"
)

var apiVersionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

type pullRecord struct {
	Image      string
	AuthHeader string
}

type fakeDaemon struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	pulls   []pullRecord
	unknown []string
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	f := &fakeDaemon{t: t}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeDaemon) host() string {
	return "tcp://" + strings.TrimPrefix(f.server.URL, "http://")
}

func (f *fakeDaemon) serve(w http.ResponseWriter, r *http.Request) {
	path := apiVersionPrefix.ReplaceAllString(r.URL.Path, "")
	w.Header().Set("Api-Version", fakeDaemonAPIVersion)
	w.Header().Set("Content-Type", "application/json")

	switch {
	case path == "/_ping":
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "OK")
	case path == "/version":
		_ = json.NewEncoder(w).Encode(map[string]string{
			"ApiVersion": fakeDaemonAPIVersion, "MinAPIVersion": "1.24",
			"Version": "27.5.0", "Os": "linux", "Arch": "amd64",
		})
	case path == "/info":
		_ = json.NewEncoder(w).Encode(map[string]any{"OSType": "linux", "Architecture": "x86_64"})
	case path == "/containers/json":
		_, _ = io.WriteString(w, "[]")
	case r.Method == http.MethodPost && path == "/images/create":
		ref := r.URL.Query().Get("fromImage")
		if tag := r.URL.Query().Get("tag"); tag != "" {
			ref += ":" + tag
		}
		f.mu.Lock()
		f.pulls = append(f.pulls, pullRecord{Image: ref, AuthHeader: r.Header.Get(registry.AuthHeader)})
		f.mu.Unlock()
		_, _ = io.WriteString(w, `{"status":"Status: Downloaded newer image"}`+"\n")
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
		if f.wasPulled(name) {
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:" + strings.Repeat("0", 64), "RepoTags": []string{name}})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"No such image"}`)
	default:
		f.mu.Lock()
		f.unknown = append(f.unknown, r.Method+" "+path)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = io.WriteString(w, `{"message":"fake daemon: not implemented"}`)
	}
}

func (f *fakeDaemon) wasPulled(name string) bool {
	named, err := reference.ParseNormalizedNamed(name)
	if err != nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pulls {
		if p.Image == named.String() {
			return true
		}
	}
	return false
}

func (f *fakeDaemon) pullAuth(t *testing.T, image string) registry.AuthConfig {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pulls {
		if p.Image == image {
			require.NotEmpty(t, p.AuthHeader, "pull of %s carried no %s header", image, registry.AuthHeader)
			raw, err := base64.URLEncoding.DecodeString(p.AuthHeader)
			require.NoError(t, err)
			var cfg registry.AuthConfig
			require.NoError(t, json.Unmarshal(raw, &cfg))
			return cfg
		}
	}
	t.Fatalf("no pull recorded for %s; pulls=%v unknown=%v", image, f.pulls, f.unknown)
	return registry.AuthConfig{}
}

func writeDockerConfig(t *testing.T, configJSON string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o600))
	t.Setenv("DOCKER_CONFIG", dir)
	// docker/cli resolves DOCKER_CONFIG once per process, so the env var alone
	// would leak the first test's directory into every later one.
	prev := config.Dir()
	config.SetDir(dir)
	t.Cleanup(func() { config.SetDir(prev) })
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "")
	return dir
}

// installCredentialHelper puts a docker-credential-<name> on PATH that answers
// every "get" with fixed credentials and logs each call to the returned file.
func installCredentialHelper(t *testing.T, name, user, secret string) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.log")
	script := fmt.Sprintf(`#!/bin/sh
read server
echo "$1 $server" >> %q
if [ "$1" = "get" ]; then
  printf '{"ServerURL":"%%s","Username":%q,"Secret":%q}' "$server"
  exit 0
fi
exit 1
`, calls, user, secret)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker-credential-"+name), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

func helperCalls(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	return string(data)
}

func deployAgainstFakeDaemon(t *testing.T, f *fakeDaemon, composeYAML string, creds []RegistryCredential) *DeployResult {
	t.Helper()
	// DockMon's own client reports a pre-existing container so a failed Up skips
	// the cleanup Down, whose compose-go 2.9 WithServicesTransform races under -race.
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"Id":"aaaaaaaaaaaa","Names":["/authtest-hub-1"],"State":"running","Labels":{"com.docker.compose.service":"hub"}}]`)
	}))
	t.Cleanup(discovery.Close)
	dockerClient, err := client.NewClientWithOpts(client.WithHost("tcp://"+strings.TrimPrefix(discovery.URL, "http://")), client.WithVersion(fakeDaemonAPIVersion))
	require.NoError(t, err)
	t.Cleanup(func() { _ = dockerClient.Close() })

	log := logrus.New()
	log.SetOutput(io.Discard)
	svc := NewService(dockerClient, log)
	return svc.Deploy(context.Background(), DeployRequest{
		DeploymentID:        "auth-test",
		ProjectName:         "authtest",
		ComposeYAML:         composeYAML,
		Action:              "up",
		PullImages:          false,
		StacksDir:           t.TempDir(),
		DockerHost:          f.host(),
		RegistryCredentials: creds,
	})
}

var testRegistryCreds = []RegistryCredential{
	{RegistryURL: "docker.io", Username: "hub-user", Password: "hub-pass"},
	{RegistryURL: privateRegistry, Username: "priv-user", Password: "priv-pass"},
}

const bothImagesCompose = `services:
  hub:
    image: ` + hubImage + `
  private:
    image: ` + privateImage + `
`

func TestComposeOwnedPull_RegistryAuthFromRequest(t *testing.T) {
	writeDockerConfig(t, `{}`)
	f := newFakeDaemon(t)

	result := deployAgainstFakeDaemon(t, f, bothImagesCompose, testRegistryCreds)
	require.False(t, result.Success, "fake daemon cannot create containers")

	hub := f.pullAuth(t, "docker.io/library/alpine:3.20")
	assert.Equal(t, "hub-user", hub.Username)
	assert.Equal(t, "hub-pass", hub.Password)
	assert.Equal(t, dockerHubRegistry, hub.ServerAddress)

	priv := f.pullAuth(t, privateImage)
	assert.Equal(t, "priv-user", priv.Username)
	assert.Equal(t, "priv-pass", priv.Password)
	assert.Equal(t, privateRegistry, priv.ServerAddress)
}

func TestComposeOwnedPull_PerRegistryCredHelperBeatsRequestCredentials(t *testing.T) {
	calls := installCredentialHelper(t, testHelperName, "helper-user", "helper-pass")
	writeDockerConfig(t, `{"credHelpers":{"`+privateRegistry+`":"`+testHelperName+`"}}`)
	f := newFakeDaemon(t)

	deployAgainstFakeDaemon(t, f, bothImagesCompose, testRegistryCreds)

	priv := f.pullAuth(t, privateImage)
	assert.Equal(t, "helper-user", priv.Username)
	assert.Equal(t, "helper-pass", priv.Password)
	assert.Equal(t, privateRegistry, priv.ServerAddress)
	assert.Contains(t, helperCalls(t, calls), "get "+privateRegistry)

	hub := f.pullAuth(t, "docker.io/library/alpine:3.20")
	assert.Equal(t, "hub-user", hub.Username)
	assert.Equal(t, "hub-pass", hub.Password)
}

func TestComposeOwnedPull_MissingCredHelperFailsPull(t *testing.T) {
	writeDockerConfig(t, `{"credHelpers":{"`+privateRegistry+`":"dockmonabsent"}}`)
	f := newFakeDaemon(t)

	result := deployAgainstFakeDaemon(t, f, bothImagesCompose, testRegistryCreds)
	require.False(t, result.Success)

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pulls {
		assert.NotEqual(t, privateImage, p.Image, "pull must not reach the daemon when the configured helper is missing")
	}
	require.NotNil(t, result.Error)
	assert.Contains(t, result.Error.Message, "docker-credential-dockmonabsent")
}

func TestComposeOwnedPull_GlobalCredsStoreIsBypassed(t *testing.T) {
	calls := installCredentialHelper(t, testHelperName, "store-user", "store-pass")
	writeDockerConfig(t, `{"credsStore":"`+testHelperName+`"}`)
	f := newFakeDaemon(t)

	deployAgainstFakeDaemon(t, f, bothImagesCompose, testRegistryCreds)

	priv := f.pullAuth(t, privateImage)
	assert.Equal(t, "priv-user", priv.Username)
	assert.Equal(t, "priv-pass", priv.Password)

	hub := f.pullAuth(t, "docker.io/library/alpine:3.20")
	assert.Equal(t, "hub-user", hub.Username)
	assert.Equal(t, "hub-pass", hub.Password)

	assert.Empty(t, helperCalls(t, calls))
}
