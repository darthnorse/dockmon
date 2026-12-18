package handlers

import (
	"context"
	"testing"

	"github.com/darthnorse/dockmon-agent/internal/docker"
	"github.com/moby/moby/api/types/container"
)

func listed(id, state string) docker.ContainerWithDigest {
	return docker.ContainerWithDigest{Summary: container.Summary{ID: id, State: container.ContainerState(state), Names: []string{"/" + id}}}
}

func (r *retryHarness) hasStream(id string) bool {
	r.h.streamsMu.RLock()
	defer r.h.streamsMu.RUnlock()
	_, ok := r.h.streams[id]
	return ok
}

func TestSyncStatsCollection_StartsRunningAndStopsTheRest(t *testing.T) {
	r := newRetryHarness(t, &statsAttempt{hangs: true})
	t.Cleanup(r.h.StopAll)
	ctx := context.Background()
	for _, id := range []string{"kept", "paused", "stopped", "removed"} {
		if err := r.h.StartContainerStats(ctx, id, id); err != nil {
			t.Fatalf("start %s: %v", id, err)
		}
	}
	r.client.listFn = func(context.Context) ([]docker.ContainerWithDigest, error) {
		return []docker.ContainerWithDigest{listed("kept", "running"), listed("paused", "paused"), listed("stopped", "exited"), listed("new", "running")}, nil
	}

	if err := r.h.SyncStatsCollection(ctx); err != nil {
		t.Fatalf("sync: %v", err)
	}

	for id, want := range map[string]bool{"kept": true, "paused": true, "new": true, "stopped": false, "removed": false} {
		if got := r.hasStream(id); got != want {
			t.Errorf("collector for %s registered = %v, want %v", id, got, want)
		}
	}
}
