package main

import (
	"net/http"
	"testing"
	"time"
)

// The SDK swap changes both values (plan item 9); everything else here must hold unchanged.
const (
	sdkFallbackAPIVersion = "1.24"
	sdkDefaultAPIVersion  = "1.51"
)

func TestDockerClients_APIVersionPrefixFromPing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		pingHeader string
		pingStatus int
		wantPrefix string
	}{
		{"daemon advertises 1.43", "1.43", http.StatusOK, "/v1.43"},
		{"ping without API-Version header", "", http.StatusOK, "/v" + sdkFallbackAPIVersion},
		{"daemon newer than client", "1.99", http.StatusOK, "/v" + sdkDefaultAPIVersion},
		{"ping fails with 404", "", http.StatusNotFound, "/v" + sdkDefaultAPIVersion},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newFakeDockerDaemon(t, func(d *fakeDockerDaemon) {
				d.pingAPIVersion = tc.pingHeader
				d.pingStatus = tc.pingStatus
				d.events = func(w http.ResponseWriter, r *http.Request, call int, done <-chan struct{}) {
					startJSONStream(w)
					blockUntilGone(r, done)
				}
				d.stats = d.events
			})
			startEventManager(t, d, "host-negotiate-events")
			startStatsStream(t, d, "host-negotiate-stats")

			events := d.waitForRequests(t, "/events", 1, 3*time.Second)[0]
			stats := d.waitForRequests(t, "/stats", 1, 3*time.Second)[0]
			if want := tc.wantPrefix + "/events"; events.path != want {
				t.Fatalf("event manager client path = %q, want %q", events.path, want)
			}
			if want := tc.wantPrefix + "/containers/" + fakeStatsContainerID + "/stats"; stats.path != want {
				t.Fatalf("stream manager client path = %q, want %q", stats.path, want)
			}
		})
	}
}
