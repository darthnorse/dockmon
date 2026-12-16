package docker

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

type recordedRequest struct {
	method, path  string
	body          map[string]json.RawMessage
	contentLength string
	bodyLen       int
}

type createRecorder struct {
	mu       sync.Mutex
	requests []recordedRequest
	host     string
}

func newCreateRecorder(t *testing.T) *createRecorder {
	t.Helper()
	rec := &createRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := recordedRequest{method: r.Method, path: r.URL.Path, contentLength: r.Header.Get("Content-Length"), bodyLen: len(raw)}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &req.body); err != nil {
				t.Errorf("%s %s: body is not JSON: %v", r.Method, r.URL.Path, err)
			}
		}
		rec.mu.Lock()
		rec.requests = append(rec.requests, req)
		rec.mu.Unlock()
		w.Header().Set("Api-Version", "1.43")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"Id":"abc","Warnings":[]}`)
		case strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		default:
			_, _ = io.WriteString(w, "OK")
		}
	}))
	t.Cleanup(srv.Close)
	rec.host = "tcp://" + srv.Listener.Addr().String()
	return rec
}

func (rec *createRecorder) only(t *testing.T) recordedRequest {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.requests) != 1 {
		t.Fatalf("requests: %+v", rec.requests)
	}
	return rec.requests[0]
}

func legacyClient(t *testing.T, rec *createRecorder, mac network.HardwareAddr) *client.Client {
	t.Helper()
	base, err := client.New(client.WithHost(rec.host), client.WithAPIVersion("1.43"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { base.Close() })
	legacy, err := LegacyMACClient(base, mac, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { legacy.Close() })
	return legacy
}

func mustMAC(t *testing.T, s string) network.HardwareAddr {
	t.Helper()
	mac, err := net.ParseMAC(s)
	if err != nil {
		t.Fatal(err)
	}
	return network.HardwareAddr(mac)
}

func createOn(t *testing.T, cli *client.Client, mode string, endpoints map[string]*network.EndpointSettings) {
	t.Helper()
	opts := client.ContainerCreateOptions{
		Config:     &container.Config{Image: "app:1"},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(mode)},
	}
	if endpoints != nil {
		opts.NetworkingConfig = &network.NetworkingConfig{EndpointsConfig: endpoints}
	}
	if _, err := cli.ContainerCreate(context.Background(), opts); err != nil {
		t.Fatalf("create: %v", err)
	}
}

func topLevelMAC(t *testing.T, req recordedRequest) (string, bool) {
	t.Helper()
	raw, ok := req.body["MacAddress"]
	if !ok {
		return "", false
	}
	var mac string
	if err := json.Unmarshal(raw, &mac); err != nil {
		t.Fatalf("MacAddress is not a string: %s", raw)
	}
	return mac, true
}

func assertContentLength(t *testing.T, req recordedRequest) {
	t.Helper()
	if req.contentLength != "" && req.contentLength != strconv.Itoa(req.bodyLen) {
		t.Errorf("Content-Length %s, body %d bytes", req.contentLength, req.bodyLen)
	}
}

func TestLegacyMACClient_CopiesTheNetworkModeEndpointMAC(t *testing.T) {
	rec := newCreateRecorder(t)
	createOn(t, legacyClient(t, rec, nil), "app_default", map[string]*network.EndpointSettings{
		"app_default": {MacAddress: mustMAC(t, "02:42:ac:11:00:99")},
	})

	req := rec.only(t)
	if req.path != "/v1.43/containers/create" {
		t.Errorf("path %s", req.path)
	}
	if mac, _ := topLevelMAC(t, req); mac != "02:42:ac:11:00:99" {
		t.Errorf("top-level MacAddress = %q", mac)
	}
	assertContentLength(t, req)
}

func TestLegacyMACClient_ExplicitMACWins(t *testing.T) {
	rec := newCreateRecorder(t)
	createOn(t, legacyClient(t, rec, mustMAC(t, "02:42:ac:11:00:aa")), "bridge", nil)

	req := rec.only(t)
	if mac, _ := topLevelMAC(t, req); mac != "02:42:ac:11:00:aa" {
		t.Errorf("top-level MacAddress = %q", mac)
	}
	assertContentLength(t, req)
}

func TestLegacyMACClient_NoMACLeavesTheBodyAlone(t *testing.T) {
	for name, endpoints := range map[string]map[string]*network.EndpointSettings{
		"no endpoints":           nil,
		"endpoint without a MAC": {"app_default": {}},
		"MAC on another network": {"other": {MacAddress: mustMAC(t, "02:42:ac:11:00:99")}},
	} {
		t.Run(name, func(t *testing.T) {
			rec := newCreateRecorder(t)
			createOn(t, legacyClient(t, rec, nil), "app_default", endpoints)
			if mac, has := topLevelMAC(t, rec.only(t)); has {
				t.Errorf("top-level MacAddress = %q, want none", mac)
			}
		})
	}
}

func TestLegacyMACClient_FallsBackToTheComposeServiceMAC(t *testing.T) {
	rec := newCreateRecorder(t)
	base, err := client.New(client.WithHost(rec.host), client.WithAPIVersion("1.43"))
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	legacy, err := LegacyMACClient(base, nil, map[string]network.HardwareAddr{"web": mustMAC(t, "02:42:ac:11:00:bb")})
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()

	_, err = legacy.ContainerCreate(context.Background(), client.ContainerCreateOptions{
		Config:     &container.Config{Image: "app:1", Labels: map[string]string{"com.docker.compose.service": "web"}},
		HostConfig: &container.HostConfig{NetworkMode: "bridge"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if mac, _ := topLevelMAC(t, rec.only(t)); mac != "02:42:ac:11:00:bb" {
		t.Errorf("top-level MacAddress = %q", mac)
	}
}

func TestLegacyMACClient_OtherRequestsPassThrough(t *testing.T) {
	rec := newCreateRecorder(t)
	cli := legacyClient(t, rec, mustMAC(t, "02:42:ac:11:00:aa"))
	if _, err := cli.ContainerStart(context.Background(), "abc", client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	req := rec.only(t)
	if req.method != http.MethodPost || req.path != "/v1.43/containers/abc/start" || len(req.body) != 0 {
		t.Errorf("request: %+v", req)
	}
}

func TestPinnedClient_UsesTheGivenVersionOverTheSameConnection(t *testing.T) {
	rec := newCreateRecorder(t)
	base, err := client.New(client.WithHost(rec.host))
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	pinned, err := PinnedClient(base, "1.51", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	if _, err := pinned.ContainerStart(context.Background(), "abc", client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	if req := rec.only(t); req.path != "/v1.51/containers/abc/start" {
		t.Errorf("path %s", req.path)
	}
}
