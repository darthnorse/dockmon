package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/stretchr/testify/require"
)

var updateGolden = flag.Bool("update-golden", false, "regenerate testdata golden files")

const (
	loaderFixturesDir  = "testdata/loader"
	loaderCaseFile     = "case.json"
	loaderGoldenFile   = "golden.json"
	loaderRootCompose  = "compose.yaml"
	stacksPlaceholder  = "<STACKS>"
	hostStacksFixedDir = "/host/stacks"
)

type loaderCase struct {
	Profiles    []string `json:"profiles"`
	HostRewrite bool     `json:"host_rewrite"`
}

type goldenMount struct {
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

type goldenService struct {
	Image       string                                 `json:"image"`
	Profiles    []string                               `json:"profiles,omitempty"`
	DependsOn   []string                               `json:"depends_on,omitempty"`
	EnvFiles    []types.EnvFile                        `json:"env_files,omitempty"`
	Environment types.MappingWithEquals                `json:"environment"`
	Ports       []types.ServicePortConfig              `json:"ports,omitempty"`
	Mounts      []goldenMount                          `json:"mounts,omitempty"`
	Networks    map[string]*types.ServiceNetworkConfig `json:"networks,omitempty"`
}

type loaderGolden struct {
	Error            string                   `json:"error,omitempty"`
	Name             string                   `json:"name,omitempty"`
	WorkingDir       string                   `json:"working_dir,omitempty"`
	Services         map[string]goldenService `json:"services,omitempty"`
	DisabledServices []string                 `json:"disabled_services,omitempty"`
	Networks         types.Networks           `json:"networks,omitempty"`
	Volumes          types.Volumes            `json:"volumes,omitempty"`
	Secrets          types.Secrets            `json:"secrets,omitempty"`
	Configs          types.Configs            `json:"configs,omitempty"`
}

// TestLoadProjectGolden pins what DockMon's loadProject produces for each
// fixture under testdata/loader. Regenerate with: go test ./compose/ -run TestLoadProjectGolden -update-golden
func TestLoadProjectGolden(t *testing.T) {
	entries, err := os.ReadDir(loaderFixturesDir)
	require.NoError(t, err)

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		t.Run(name, func(t *testing.T) {
			caseDir := filepath.Join(loaderFixturesDir, name)
			got := runLoaderCase(t, caseDir, name)

			goldenPath := filepath.Join(caseDir, loaderGoldenFile)
			if *updateGolden {
				require.NoError(t, os.WriteFile(goldenPath, got, 0o644))
				return
			}
			want, err := os.ReadFile(goldenPath)
			require.NoError(t, err, "missing golden; run with -update-golden")
			require.Equal(t, string(want), string(got))
		})
	}
}

func runLoaderCase(t *testing.T, caseDir, projectName string) []byte {
	t.Helper()

	var cfg loaderCase
	if raw, err := os.ReadFile(filepath.Join(caseDir, loaderCaseFile)); err == nil {
		require.NoError(t, json.Unmarshal(raw, &cfg))
	}

	stacksDir := filepath.Join(t.TempDir(), "stacks")
	composeYAML, err := os.ReadFile(filepath.Join(caseDir, loaderRootCompose))
	require.NoError(t, err)
	composeFile, err := WriteStackComposeFile(stacksDir, projectName, string(composeYAML))
	require.NoError(t, err)
	copyFixtureTree(t, caseDir, filepath.Dir(composeFile))

	hostWorkingDir := ""
	if cfg.HostRewrite {
		hostWorkingDir = filepath.Join(hostStacksFixedDir, projectName)
	}

	project, loadErr := newTestService().loadProject(context.Background(), composeFile, projectName, cfg.Profiles, hostWorkingDir)

	var g loaderGolden
	if loadErr != nil {
		g.Error = loadErr.Error()
	} else {
		g = normalizeProject(project)
	}

	out, err := json.MarshalIndent(g, "", "  ")
	require.NoError(t, err)
	out = append(out, '\n')

	for _, root := range candidateRoots(stacksDir) {
		out = bytes.ReplaceAll(out, []byte(root), []byte(stacksPlaceholder))
	}
	return out
}

func candidateRoots(dir string) []string {
	roots := []string{dir}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dir {
		roots = append(roots, resolved)
	}
	return roots
}

func copyFixtureTree(t *testing.T, src, dst string) {
	t.Helper()
	skip := map[string]bool{loaderCaseFile: true, loaderGoldenFile: true, loaderRootCompose: true}
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if rel == d.Name() && skip[rel] {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	require.NoError(t, err)
}

func normalizeProject(p *types.Project) loaderGolden {
	g := loaderGolden{
		Name:       p.Name,
		WorkingDir: p.WorkingDir,
		Services:   make(map[string]goldenService, len(p.Services)),
		Networks:   p.Networks,
		Volumes:    p.Volumes,
		Secrets:    p.Secrets,
		Configs:    p.Configs,
	}
	for name, svc := range p.Services {
		gs := goldenService{
			Image:       svc.Image,
			Profiles:    svc.Profiles,
			EnvFiles:    svc.EnvFiles,
			Environment: svc.Environment,
			Ports:       svc.Ports,
			Networks:    svc.Networks,
		}
		for dep := range svc.DependsOn {
			gs.DependsOn = append(gs.DependsOn, dep)
		}
		sort.Strings(gs.DependsOn)
		for _, v := range svc.Volumes {
			gs.Mounts = append(gs.Mounts, goldenMount{Type: v.Type, Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly})
		}
		g.Services[name] = gs
	}
	for name := range p.DisabledServices {
		g.DisabledServices = append(g.DisabledServices, name)
	}
	sort.Strings(g.DisabledServices)
	return g
}

func TestLoaderFixturesHaveNoStrayPaths(t *testing.T) {
	err := filepath.WalkDir(loaderFixturesDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != loaderGoldenFile {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), os.TempDir()) {
			t.Errorf("%s contains an unnormalized temp path", path)
		}
		return nil
	})
	require.NoError(t, err)
}
