package dockertest

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Engine is a set of responses captured from one real daemon.
type Engine struct {
	Dir        string
	APIVersion string
}

var (
	Docker24 = Engine{Dir: "docker24", APIVersion: "1.43"}
	Docker29 = Engine{Dir: "docker29", APIVersion: "1.52"}
)

// Engines lists every captured engine.
var Engines = []Engine{Docker24, Docker29}

// NewEngine starts a daemon that serves the engine's captured container,
// image and network reads.
func NewEngine(t *testing.T, e Engine) *Daemon {
	t.Helper()
	d := New(t, e.APIVersion)
	d.ServeFixtures(t, e)
	return d
}

// ServeFixtures routes container, image and network reads to the captured files.
func (d *Daemon) ServeFixtures(t *testing.T, e Engine) {
	t.Helper()
	containers := indexByIDAndName(t, e, "container_inspect_*.json")
	networks := indexByIDAndName(t, e, "network_inspect_*.json")
	list := Fixture(t, e.Dir, "containers_list.json")
	netList := Fixture(t, e.Dir, "networks_list.json")
	img := Fixture(t, e.Dir, "image_inspect.json")
	var imgMeta struct{ Id string }
	if err := json.Unmarshal(img, &imgMeta); err != nil {
		t.Fatalf("image fixture: %v", err)
	}

	d.Handle("GET /containers/json", func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, list)
	})
	d.Handle("GET /containers/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		if b, ok := containers[r.PathValue("id")]; ok {
			WriteJSON(w, http.StatusOK, b)
			return
		}
		WriteError(w, http.StatusNotFound, "No such container: "+r.PathValue("id"))
	})
	d.Handle("GET /images/{id}/json", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == imgMeta.Id {
			WriteJSON(w, http.StatusOK, img)
			return
		}
		WriteError(w, http.StatusNotFound, "No such image: "+r.PathValue("id"))
	})
	d.Handle("GET /networks", func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, netList)
	})
	d.Handle("GET /networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		if b, ok := networks[r.PathValue("id")]; ok {
			WriteJSON(w, http.StatusOK, b)
			return
		}
		WriteError(w, http.StatusNotFound, "network "+r.PathValue("id")+" not found")
	})
}

func indexByIDAndName(t *testing.T, e Engine, glob string) map[string][]byte {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(FixtureDir(), e.Dir, glob))
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures %s/%s: %v", e.Dir, glob, err)
	}
	out := make(map[string][]byte)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		var meta struct{ Id, Name string }
		if err := json.Unmarshal(b, &meta); err != nil {
			t.Fatalf("decode %s: %v", f, err)
		}
		out[meta.Id] = b
		out[strings.TrimPrefix(meta.Name, "/")] = b
	}
	return out
}
