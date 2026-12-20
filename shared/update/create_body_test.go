package update

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
	"github.com/sirupsen/logrus"
)

const (
	fakeOldID = "0123456789ab0123456789ab0123456789ab0123456789ab0123456789ab0123"
	fakeNewID = "fedcba987654fedcba987654fedcba987654fedcba987654fedcba987654fedc"
)

var apiVersionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

// fakeDaemon serves the calls of a successful Update and records what DockMon sends on the wire.
type fakeDaemon struct {
	t          *testing.T
	oldInspect string
	// failPinnedInspect fails the API 1.51 inspect that reads the configured MAC.
	failPinnedInspect bool

	mu         sync.Mutex
	createBody map[string]any
	mutations  []string
	connects   map[string]map[string]any
	endpoints  map[string]json.RawMessage
}

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := apiVersionPrefix.ReplaceAllString(r.URL.Path, "")
	body, _ := io.ReadAll(r.Body)
	d.mu.Lock()
	defer d.mu.Unlock()

	switch {
	case d.failPinnedInspect && r.URL.Path == "/v1.51/containers/"+fakeOldID+"/json":
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"message":"boom"}`)
	case path == "/_ping":
		io.WriteString(w, "OK")
	case r.Method == http.MethodPost && path == "/images/create":
		io.WriteString(w, `{"status":"Pull complete"}`+"\n")
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		io.WriteString(w, `{"Id":"sha256:img","Config":{"Env":[],"Labels":{}}}`)
	case r.Method == http.MethodGet && path == "/containers/json":
		io.WriteString(w, `[]`)
	case r.Method == http.MethodGet && path == "/containers/"+fakeOldID+"/json":
		io.WriteString(w, d.oldInspect)
	case r.Method == http.MethodGet && path == "/containers/"+fakeNewID+"/json":
		networks, _ := json.Marshal(d.endpoints)
		io.WriteString(w, `{"Id":"`+fakeNewID+`","Name":"/web","State":{"Running":true,"Health":{"Status":"healthy"}},`+
			`"Config":{},"HostConfig":{},"NetworkSettings":{"Networks":`+string(networks)+`}}`)
	case r.Method == http.MethodPost && path == "/containers/create":
		if err := json.Unmarshal(body, &d.createBody); err != nil {
			d.t.Errorf("create body is not JSON: %v", err)
		}
		var req struct {
			NetworkingConfig *struct{ EndpointsConfig map[string]json.RawMessage }
		}
		json.Unmarshal(body, &req)
		if req.NetworkingConfig != nil {
			for name, ep := range req.NetworkingConfig.EndpointsConfig {
				d.endpoints[name] = ep
			}
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"Id":"`+fakeNewID+`","Warnings":[]}`)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/networks/") && strings.HasSuffix(path, "/connect"):
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/networks/"), "/connect")
		var req map[string]any
		if err := json.Unmarshal(body, &req); err != nil {
			d.t.Errorf("connect body is not JSON: %v", err)
		}
		d.connects[name] = req
		var raw struct{ EndpointConfig json.RawMessage }
		json.Unmarshal(body, &raw)
		d.endpoints[name] = raw.EndpointConfig
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && (strings.HasSuffix(path, "/stop") || strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/start")):
		d.mutations = append(d.mutations, r.Method+" "+path)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
		d.mutations = append(d.mutations, r.Method+" "+path)
		w.WriteHeader(http.StatusNoContent)
	default:
		d.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"not found"}`)
	}
}

// runUpdateAgainstFake drives a full Update over HTTP and returns what the fake daemon received.
func runUpdateAgainstFake(t *testing.T, apiVersion, oldInspect string) *fakeDaemon {
	t.Helper()
	d, result := updateAgainstFake(t, apiVersion, oldInspect)
	if !result.Success {
		t.Fatalf("update failed: %s", result.Error)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.createBody == nil {
		t.Fatal("no create request reached the daemon")
	}
	return d
}

func updateAgainstFake(t *testing.T, apiVersion, oldInspect string, opts ...func(*fakeDaemon)) (*fakeDaemon, *UpdateResult) {
	t.Helper()
	d := &fakeDaemon{t: t, oldInspect: oldInspect, connects: map[string]map[string]any{}, endpoints: map[string]json.RawMessage{}}
	for _, opt := range opts {
		opt(d)
	}
	server := httptest.NewServer(d)
	t.Cleanup(server.Close)

	cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion(apiVersion), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	log := logrus.New()
	log.SetOutput(io.Discard)

	result := NewUpdater(cli, log, UpdaterOptions{SupportsNetworkingConfig: !versions.LessThan(apiVersion, "1.44")}).Update(context.Background(), UpdateRequest{
		ContainerID:   fakeOldID,
		NewImage:      "app:2",
		StopTimeout:   1,
		HealthTimeout: 5,
	})
	return d, result
}

func inspectJSON(networkMode, portBindings, networks string) string {
	return inspectJSONWithMAC(networkMode, portBindings, networks, "")
}

func inspectJSONWithMAC(networkMode, portBindings, networks, mac string) string {
	return `{"Id":"` + fakeOldID + `","Name":"/web","Image":"sha256:old",` +
		`"State":{"Running":true},` +
		`"Config":{"Image":"app:1","Cmd":["sleep","600"],"Env":["A=1"],"Labels":{},"MacAddress":"` + mac + `"},` +
		`"HostConfig":{"NetworkMode":"` + networkMode + `","PortBindings":` + portBindings + `},` +
		`"NetworkSettings":{"Networks":` + networks + `}}`
}

var createBodyAPIVersions = []string{"1.43", "1.44"}

func jsonField(t *testing.T, value any, path ...string) (any, bool) {
	t.Helper()
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("%v: parent of %q is %T, not an object", path, key, value)
		}
		if value, ok = object[key]; !ok {
			return nil, false
		}
	}
	return value, true
}

func assertJSONField(t *testing.T, value any, want any, path ...string) {
	t.Helper()
	got, ok := jsonField(t, value, path...)
	if !ok {
		t.Errorf("%s: absent, want %v", strings.Join(path, "."), want)
		return
	}
	if got != want {
		t.Errorf("%s = %#v, want %#v", strings.Join(path, "."), got, want)
	}
}

func assertJSONFieldAbsent(t *testing.T, value any, path ...string) {
	t.Helper()
	if got, ok := jsonField(t, value, path...); ok {
		t.Errorf("%s = %#v, want absent", strings.Join(path, "."), got)
	}
}

func assertNoAddressFields(t *testing.T, endpoint any) {
	t.Helper()
	assertJSONField(t, endpoint, nil, "IPAMConfig")
	for _, key := range []string{"IPAddress", "GlobalIPv6Address", "Gateway", "IPv6Gateway", "MacAddress"} {
		assertJSONField(t, endpoint, "", key)
	}
}

// sentEndpoint returns the endpoint DockMon sent for a network: in the create request from API
// 1.44, as compose does, and by a connect after create below it.
func sentEndpoint(t *testing.T, d *fakeDaemon, api, name string) any {
	t.Helper()
	path := []string{"NetworkingConfig", "EndpointsConfig", name}
	if versions.LessThan(api, "1.44") {
		if _, ok := jsonField(t, d.createBody, path...); ok {
			t.Errorf("API %s: %s sent at create", api, name)
		}
		endpoint, ok := jsonField(t, d.connects[name], "EndpointConfig")
		if !ok {
			t.Fatalf("API %s: network %s was not connected", api, name)
		}
		return endpoint
	}
	endpoint, ok := jsonField(t, d.createBody, path...)
	if !ok {
		t.Fatalf("API %s: network %s not sent at create", api, name)
	}
	if _, connected := d.connects[name]; connected {
		t.Errorf("API %s: %s connected after create too", api, name)
	}
	return endpoint
}

func TestCreateBody_NoStaticIPSendsAddresslessEndpoint(t *testing.T) {
	for _, api := range createBodyAPIVersions {
		t.Run(api, func(t *testing.T) {
			d := runUpdateAgainstFake(t, api, inspectJSON("lan", `{}`,
				`{"lan":{"IPAMConfig":null,"Aliases":["0123456789ab"],"NetworkID":"n1","IPAddress":"172.30.0.2","IPPrefixLen":24,"Gateway":"172.30.0.1","MacAddress":"02:42:ac:1e:00:02"}}`))

			if versions.LessThan(api, "1.44") {
				assertJSONFieldAbsent(t, d.createBody, "NetworkingConfig")
			} else {
				lan, ok := jsonField(t, d.createBody, "NetworkingConfig", "EndpointsConfig", "lan")
				if !ok {
					t.Fatal("NetworkMode endpoint lan not sent at create")
				}
				assertNoAddressFields(t, lan)
			}
			assertJSONField(t, d.createBody, "lan", "HostConfig", "NetworkMode")
			if len(d.connects) != 0 {
				t.Errorf("want no network connects, got %v", d.connects)
			}
		})
	}
}

func TestCreateBody_EndpointWithoutStaticIPCarriesNoAddresses(t *testing.T) {
	for _, api := range createBodyAPIVersions {
		t.Run(api, func(t *testing.T) {
			d := runUpdateAgainstFake(t, api, inspectJSON("lan", `{}`,
				`{"lan":{"IPAMConfig":{"IPv4Address":"","IPv6Address":""},"Aliases":["web","0123456789ab"],"NetworkID":"n1",`+
					`"IPAddress":"172.30.0.2","IPPrefixLen":24,"Gateway":"172.30.0.1","GlobalIPv6Address":"fd00::2","MacAddress":"02:42:ac:1e:00:02"},`+
					`"other":{"IPAMConfig":null,"Aliases":["db"],"NetworkID":"n2","IPAddress":"172.31.0.2"}}`))

			lan, ok := jsonField(t, d.createBody, "NetworkingConfig", "EndpointsConfig", "lan")
			if !ok {
				t.Fatal("primary endpoint lan not sent at create")
			}
			assertNoAddressFields(t, lan)
			assertNoAddressFields(t, sentEndpoint(t, d, api, "other"))
		})
	}
}

func TestCreateBody_StaticIPv4AndIPv6RoundTrip(t *testing.T) {
	for _, api := range createBodyAPIVersions {
		t.Run(api, func(t *testing.T) {
			d := runUpdateAgainstFake(t, api, inspectJSON("lan", `{}`,
				`{"lan":{"IPAMConfig":{"IPv4Address":"172.30.0.10","IPv6Address":"fd00:30::10"},"NetworkID":"n1","IPAddress":"172.30.0.10","GlobalIPv6Address":"fd00:30::10"},`+
					`"backend":{"IPAMConfig":{"IPv4Address":"172.31.0.20","IPv6Address":"fd00:31::20"},"NetworkID":"n2","IPAddress":"172.31.0.20","GlobalIPv6Address":"fd00:31::20"}}`))

			lan, ok := jsonField(t, d.createBody, "NetworkingConfig", "EndpointsConfig", "lan")
			if !ok {
				t.Fatal("primary endpoint lan not sent at create")
			}
			assertJSONField(t, lan, "172.30.0.10", "IPAMConfig", "IPv4Address")
			assertJSONField(t, lan, "fd00:30::10", "IPAMConfig", "IPv6Address")
			assertJSONField(t, lan, "", "IPAddress")

			backend := sentEndpoint(t, d, api, "backend")
			assertJSONField(t, backend, "172.31.0.20", "IPAMConfig", "IPv4Address")
			assertJSONField(t, backend, "fd00:31::20", "IPAMConfig", "IPv6Address")
		})
	}
}

func TestCreateBody_PortBindingHostIPsRoundTrip(t *testing.T) {
	bindings := `{"80/tcp":[{"HostIp":"","HostPort":"8080"}],"81/tcp":[{"HostIp":"0.0.0.0","HostPort":"8081"}],` +
		`"82/tcp":[{"HostIp":"::","HostPort":"8082"}],"83/tcp":[{"HostIp":"192.168.1.10","HostPort":"8083"}],` +
		`"84/udp":[{"HostPort":"8084"}]}`
	want := map[string][2]string{
		"80/tcp": {"", "8080"},
		"81/tcp": {"0.0.0.0", "8081"},
		"82/tcp": {"::", "8082"},
		"83/tcp": {"192.168.1.10", "8083"},
		"84/udp": {"", "8084"},
	}
	for _, api := range createBodyAPIVersions {
		t.Run(api, func(t *testing.T) {
			d := runUpdateAgainstFake(t, api, inspectJSON("bridge", bindings, `{"bridge":{"NetworkID":"b1","IPAddress":"172.17.0.2"}}`))

			sent, _ := jsonField(t, d.createBody, "HostConfig", "PortBindings")
			ports, ok := sent.(map[string]any)
			if !ok || len(ports) != len(want) {
				t.Fatalf("PortBindings = %#v, want %d ports", sent, len(want))
			}
			for port, w := range want {
				list, ok := ports[port].([]any)
				if !ok || len(list) != 1 {
					t.Errorf("%s: bindings = %#v, want one", port, ports[port])
					continue
				}
				assertJSONField(t, list[0], w[0], "HostIp")
				assertJSONField(t, list[0], w[1], "HostPort")
			}
		})
	}
}

// The typed API decodes addresses, so a malformed one in inspect fails the update before anything changes.
func TestCreateBody_MalformedAddressFailsBeforeAnyChange(t *testing.T) {
	cases := map[string][2]string{
		"endpoint IPAM": {`{}`, `{"lan":{"IPAMConfig":{"IPv4Address":"not-an-ip"},"NetworkID":"n1"}}`},
		"endpoint IP":   {`{}`, `{"lan":{"NetworkID":"n1","IPAddress":"garbage"}}`},
		"host IP":       {`{"85/tcp":[{"HostIp":"bogus","HostPort":"8085"}]}`, `{"lan":{"NetworkID":"n1"}}`},
	}
	for name, c := range cases {
		for _, api := range createBodyAPIVersions {
			t.Run(name+"/"+api, func(t *testing.T) {
				d, result := updateAgainstFake(t, api, inspectJSON("lan", c[0], c[1]))
				if result.Success || !strings.Contains(result.Error, "failed to inspect container") {
					t.Fatalf("want an inspect failure, got success=%v error=%q", result.Success, result.Error)
				}
				d.mu.Lock()
				defer d.mu.Unlock()
				if d.createBody != nil {
					t.Error("a create request reached the daemon")
				}
			})
		}
	}
}

func TestCreateBody_IPv6IsSentCanonical(t *testing.T) {
	for _, api := range createBodyAPIVersions {
		t.Run(api, func(t *testing.T) {
			d := runUpdateAgainstFake(t, api, inspectJSON("lan", `{}`,
				`{"lan":{"IPAMConfig":{"IPv6Address":"fd00:DEAD:0::10"},"NetworkID":"n1"}}`))

			lan, ok := jsonField(t, d.createBody, "NetworkingConfig", "EndpointsConfig", "lan")
			if !ok {
				t.Fatal("primary endpoint lan not sent at create")
			}
			assertJSONField(t, lan, "fd00:dead::10", "IPAMConfig", "IPv6Address")
		})
	}
}

func TestCreateBody_ConfiguredMACIsSentTopLevelBelowAPI144AndOnTheEndpointFrom144(t *testing.T) {
	const mac = "02:42:dc:00:00:5a"
	for _, api := range createBodyAPIVersions {
		t.Run(api, func(t *testing.T) {
			d := runUpdateAgainstFake(t, api, inspectJSONWithMAC("lan", `{}`,
				`{"lan":{"IPAMConfig":{"IPv4Address":"172.30.0.10"},"NetworkID":"n1","IPAddress":"172.30.0.10","MacAddress":"`+mac+`"}}`, mac))

			if versions.LessThan(api, "1.44") {
				assertJSONField(t, d.createBody, mac, "MacAddress")
				assertJSONField(t, d.createBody, "", "NetworkingConfig", "EndpointsConfig", "lan", "MacAddress")
			} else {
				assertJSONFieldAbsent(t, d.createBody, "MacAddress")
				assertJSONField(t, d.createBody, mac, "NetworkingConfig", "EndpointsConfig", "lan", "MacAddress")
			}
		})
	}
}

func TestUpdate_UnreadableConfiguredMACFailsBeforeAnyContainerChange(t *testing.T) {
	d, result := updateAgainstFake(t, "1.52", inspectJSON("lan", `{}`, `{"lan":{"NetworkID":"n1"}}`),
		func(d *fakeDaemon) { d.failPinnedInspect = true })

	if result.Success || !strings.Contains(result.Error, "MAC") {
		t.Fatalf("want a MAC read failure, got success=%v error=%q", result.Success, result.Error)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.createBody != nil || len(d.mutations) > 0 {
		t.Errorf("the container was changed: create=%v mutations=%v", d.createBody != nil, d.mutations)
	}
}

func TestUpdate_EngineBelowMinimumAPIFailsBeforeAnyChange(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Api-Version", "1.39")
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			io.WriteString(w, "OK")
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"message":"client version 1.57 is too new"}`)
	}))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost(server.URL), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	log := logrus.New()
	log.SetOutput(io.Discard)

	result := NewUpdater(cli, log, UpdaterOptions{}).Update(context.Background(), UpdateRequest{ContainerID: fakeOldID, NewImage: "app:2"})

	if result.Success || !strings.Contains(result.Error, "too old") || !strings.Contains(result.Error, "1.39") {
		t.Fatalf("result: success=%v error=%q", result.Success, result.Error)
	}
	for _, r := range requests {
		if !strings.HasSuffix(r, "/_ping") {
			t.Errorf("request after a failed negotiation: %s", r)
		}
	}
}

func TestCreateBody_SecondaryNetworkMAC(t *testing.T) {
	for _, api := range createBodyAPIVersions {
		t.Run(api, func(t *testing.T) {
			d := runUpdateAgainstFake(t, api, inspectJSON("backend", `{}`,
				`{"backend":{"IPAMConfig":null,"NetworkID":"n1","IPAddress":"172.20.0.4","MacAddress":"ce:71:9f:48:36:9e"},`+
					`"macvlan":{"IPAMConfig":{"IPv4Address":"192.168.1.99"},"NetworkID":"n2","IPAddress":"192.168.1.99","MacAddress":"`+secondaryMAC+`"}}`))

			macvlan := sentEndpoint(t, d, api, "macvlan")
			assertJSONField(t, macvlan, "192.168.1.99", "IPAMConfig", "IPv4Address")
			if versions.LessThan(api, "1.44") {
				assertJSONField(t, macvlan, "", "MacAddress")
				return
			}
			assertJSONField(t, macvlan, secondaryMAC, "MacAddress")
			backend, ok := jsonField(t, d.createBody, "NetworkingConfig", "EndpointsConfig", "backend")
			if !ok {
				t.Fatal("NetworkMode endpoint backend not sent at create")
			}
			assertJSONField(t, backend, "", "MacAddress")
		})
	}
}

// On the default bridge the bridge endpoint goes with the custom ones, or create would replace it.
func TestCreateBody_DefaultBridgeSendsBridgeEndpointWithCustomNetworks(t *testing.T) {
	for _, api := range createBodyAPIVersions {
		t.Run(api, func(t *testing.T) {
			d := runUpdateAgainstFake(t, api, inspectJSONWithMAC("bridge", `{}`,
				`{"bridge":{"NetworkID":"b1","IPAddress":"172.17.0.2","MacAddress":"`+configuredMAC+`"},`+
					`"lan":{"IPAMConfig":{"IPv4Address":"172.30.0.10"},"NetworkID":"n1","IPAddress":"172.30.0.10","MacAddress":"`+secondaryMAC+`"}}`, configuredMAC))

			lan := sentEndpoint(t, d, api, "lan")
			assertJSONField(t, lan, "172.30.0.10", "IPAMConfig", "IPv4Address")
			if versions.LessThan(api, "1.44") {
				return
			}
			assertJSONField(t, lan, secondaryMAC, "MacAddress")
			bridge, ok := jsonField(t, d.createBody, "NetworkingConfig", "EndpointsConfig", "bridge")
			if !ok {
				t.Fatal("bridge endpoint not sent at create")
			}
			assertJSONField(t, bridge, configuredMAC, "MacAddress")
		})
	}
}
