package docker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/darthnorse/dockmon-agent/internal/config"
	"github.com/darthnorse/dockmon-agent/internal/dockertest"
	"github.com/sirupsen/logrus"
)

func newDaemonClient(t *testing.T, d *dockertest.Daemon) *Client {
	t.Helper()
	log := logrus.New()
	log.SetOutput(io.Discard)
	c, err := NewClient(&config.Config{DockerHost: d.Host()}, log)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestListNetworks_CapturedDaemons(t *testing.T) {
	want := map[string]map[string]NetworkInfo{
		"docker24": {
			"bridge":                {Subnet: "172.18.0.0/16", IsBuiltin: true, ContainerCount: 1},
			"agentpre-fixture-net":  {Subnet: "172.31.250.0/24", ContainerCount: 1},
			"agentpre-fixture-net6": {Subnet: "172.31.251.0/24", ContainerCount: 1},
		},
		"docker29": {
			"bridge":                {Subnet: "172.17.0.0/16", IsBuiltin: true, ContainerCount: 1},
			"agentpre-fixture-net":  {Subnet: "172.31.250.0/24", ContainerCount: 1},
			"agentpre-fixture-net6": {Subnet: "172.31.251.0/24", ContainerCount: 1},
		},
	}
	for _, e := range dockertest.Engines {
		t.Run(e.Dir, func(t *testing.T) {
			d := dockertest.NewEngine(t, e)
			nets, err := newDaemonClient(t, d).ListNetworks(context.Background())
			if err != nil {
				t.Fatalf("ListNetworks: %v", err)
			}
			if len(nets) != 3 {
				t.Fatalf("got %d networks", len(nets))
			}
			for _, n := range nets {
				w, ok := want[e.Dir][n.Name]
				if !ok {
					t.Fatalf("unexpected network %q", n.Name)
				}
				if n.Subnet != w.Subnet || n.IsBuiltin != w.IsBuiltin || n.ContainerCount != w.ContainerCount {
					t.Errorf("%s: subnet=%q builtin=%v count=%d, want %+v", n.Name, n.Subnet, n.IsBuiltin, n.ContainerCount, w)
				}
				if len(n.ID) != 12 || n.Driver != "bridge" || n.Scope != "local" || !strings.HasSuffix(n.Created, "Z") {
					t.Errorf("%s: id=%q driver=%q scope=%q created=%q", n.Name, n.ID, n.Driver, n.Scope, n.Created)
				}
			}
			if got := len(d.RequestsTo(http.MethodGet, "/networks")); got != 1 {
				t.Errorf("network list calls: %d", got)
			}
		})
	}
}

// The typed API decodes subnets, so a malformed one fails the whole listing.
func TestListNetworks_MalformedIPAMFromDaemonFailsTheList(t *testing.T) {
	d := dockertest.New(t, "1.52")
	body := `[{"Name":"odd","Id":"0123456789abcdef0123","Created":"2026-01-02T03:04:05Z","Scope":"local","Driver":"bridge",
	  "IPAM":{"Driver":"default","Config":[{"Subnet":"not-a-cidr","Gateway":"999.1.1.1","IPRange":""}]},"Containers":{}}]`
	d.Handle("GET /networks", func(w http.ResponseWriter, r *http.Request) {
		dockertest.WriteJSON(w, http.StatusOK, []byte(body))
	})

	if _, err := newDaemonClient(t, d).ListNetworks(context.Background()); err == nil {
		t.Fatal("ListNetworks succeeded on a malformed subnet")
	}
}

func TestListNetworks_EmptyGatewayAndNoSubnet(t *testing.T) {
	d := dockertest.New(t, "1.52")
	body := `[{"Name":"nosubnet","Id":"fedcba98765432100000","Created":"2026-01-02T03:04:05Z","Scope":"local","Driver":"null",
	  "IPAM":{"Driver":"default","Config":[]},"Containers":{}},
	 {"Name":"emptygw","Id":"aaaaaaaaaaaabbbbbbbb","Created":"2026-01-02T03:04:05Z","Scope":"local","Driver":"bridge",
	  "IPAM":{"Driver":"default","Config":[{"Subnet":"fd00:1::/64","Gateway":""}]},"Containers":{}}]`
	var list []json.RawMessage
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	d.Handle("GET /networks", func(w http.ResponseWriter, r *http.Request) {
		dockertest.WriteJSON(w, http.StatusOK, []byte(body))
	})
	d.Handle("GET /networks/{id}", func(w http.ResponseWriter, r *http.Request) {
		for _, raw := range list {
			if strings.Contains(string(raw), `"Id":"`+r.PathValue("id")+`"`) {
				dockertest.WriteJSON(w, http.StatusOK, raw)
				return
			}
		}
		dockertest.WriteError(w, http.StatusNotFound, "not found")
	})

	nets, err := newDaemonClient(t, d).ListNetworks(context.Background())
	if err != nil {
		t.Fatalf("ListNetworks: %v", err)
	}
	got := map[string]string{}
	for _, n := range nets {
		got[n.Name] = n.Subnet
	}
	want := map[string]string{"nosubnet": "", "emptygw": "fd00:1::/64"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("subnets: %v, want %v", got, want)
	}
}

func TestCreateNetwork_RequestBody(t *testing.T) {
	cases := []struct {
		name, driver, subnet, gateway string
		internal                      bool
		wantIPAM                      any
	}{
		{"v4-gateway", "bridge", "172.30.0.0/16", "172.30.0.1", true,
			map[string]any{"Driver": "", "Config": []any{map[string]any{"Subnet": "172.30.0.0/16", "Gateway": "172.30.0.1"}}, "Options": nil}},
		{"v4-no-gateway", "", "10.9.0.0/24", "", false,
			map[string]any{"Driver": "", "Config": []any{map[string]any{"Subnet": "10.9.0.0/24"}}, "Options": nil}},
		{"v6", "bridge", "fd00:beef::/64", "fd00:beef::1", false,
			map[string]any{"Driver": "", "Config": []any{map[string]any{"Subnet": "fd00:beef::/64", "Gateway": "fd00:beef::1"}}, "Options": nil}},
		{"no-subnet", "macvlan", "", "172.30.0.1", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := dockertest.New(t, "1.52")
			const id = "1111111111112222222222223333333333334444444444445555555555556666"
			d.Handle("POST /networks/create", func(w http.ResponseWriter, r *http.Request) {
				dockertest.WriteJSON(w, http.StatusCreated, []byte(`{"Id":"`+id+`","Warning":""}`))
			})
			d.Handle("GET /networks/{id}", func(w http.ResponseWriter, r *http.Request) {
				ipam := `[]`
				if tc.subnet != "" {
					ipam = `[{"Subnet":"` + tc.subnet + `","Gateway":"` + tc.gateway + `"}]`
				}
				dockertest.WriteJSON(w, http.StatusOK, []byte(`{"Name":"n","Id":"`+id+`","Created":"2026-01-02T03:04:05.5-07:00","Scope":"local","Driver":"bridge","IPAM":{"Driver":"default","Config":`+ipam+`},"Containers":{}}`))
			})

			info, err := newDaemonClient(t, d).CreateNetwork(context.Background(), "n", tc.driver, tc.subnet, tc.gateway, tc.internal)
			if err != nil {
				t.Fatalf("CreateNetwork: %v", err)
			}
			if info.ID != id[:12] || info.Subnet != tc.subnet || info.Created != "2026-01-02T10:04:05Z" {
				t.Errorf("info: %+v", info)
			}

			reqs := d.RequestsTo(http.MethodPost, "/networks/create")
			if len(reqs) != 1 {
				t.Fatalf("create calls: %d", len(reqs))
			}
			var body map[string]any
			if err := json.Unmarshal(reqs[0].Body, &body); err != nil {
				t.Fatalf("body: %v", err)
			}
			wantDriver := tc.driver
			if wantDriver == "" {
				wantDriver = "bridge"
			}
			if body["Name"] != "n" || body["Driver"] != wantDriver || body["Internal"] != tc.internal {
				t.Errorf("body: %s", reqs[0].Body)
			}
			if !reflect.DeepEqual(body["IPAM"], tc.wantIPAM) {
				t.Errorf("IPAM: %#v, want %#v (body %s)", body["IPAM"], tc.wantIPAM, reqs[0].Body)
			}
			for _, k := range []string{"EnableIPv4", "EnableIPv6", "Attachable", "Ingress", "ConfigOnly", "ConfigFrom", "Labels", "Options"} {
				if v := body[k]; v != nil && v != false {
					t.Errorf("%s = %v; today it is left to the daemon default", k, v)
				}
			}
		})
	}
}

func TestCreateNetwork_MalformedSubnetIsRejectedBeforeTheDaemon(t *testing.T) {
	d := dockertest.New(t, "1.52")
	if _, err := newDaemonClient(t, d).CreateNetwork(context.Background(), "n", "bridge", "not-a-cidr", "also-bad", false); err == nil {
		t.Fatal("CreateNetwork accepted a malformed subnet")
	}
	if reqs := d.RequestsTo(http.MethodPost, "/networks/create"); len(reqs) != 0 {
		t.Errorf("create calls: %d", len(reqs))
	}
}

func TestFilterDockerNetworkIPs(t *testing.T) {
	input := []string{"172.17.0.1", "172.18.0.1", "172.31.250.5", "172.31.251.9", "192.168.1.10", "fd00:dead:beef::5", "2001:db8::1", "not-an-ip", ""}

	t.Run("docker24", func(t *testing.T) {
		d := dockertest.NewEngine(t, dockertest.Docker24)
		got := newDaemonClient(t, d).FilterDockerNetworkIPs(context.Background(), input)
		want := []string{"172.17.0.1", "192.168.1.10", "2001:db8::1"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("docker29", func(t *testing.T) {
		d := dockertest.NewEngine(t, dockertest.Docker29)
		got := newDaemonClient(t, d).FilterDockerNetworkIPs(context.Background(), input)
		want := []string{"172.18.0.1", "192.168.1.10", "2001:db8::1"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("a malformed subnet fails the listing, so input is returned unchanged", func(t *testing.T) {
		d := dockertest.New(t, "1.52")
		d.Handle("GET /networks", func(w http.ResponseWriter, r *http.Request) {
			dockertest.WriteJSON(w, http.StatusOK, []byte(`[
			  {"Name":"a","Id":"a1","IPAM":{"Config":[{"Subnet":"garbage"},{"Subnet":""},{"Subnet":"10.0.0.0/8","Gateway":"bogus"}]}},
			  {"Name":"b","Id":"b1","IPAM":{"Config":null}}]`))
		})
		input := []string{"10.1.2.3", "192.168.1.10", "junk"}
		got := newDaemonClient(t, d).FilterDockerNetworkIPs(context.Background(), input)
		if !reflect.DeepEqual(got, input) {
			t.Errorf("got %v", got)
		}
	})
	t.Run("no usable subnet returns input unchanged", func(t *testing.T) {
		d := dockertest.New(t, "1.52")
		d.Handle("GET /networks", func(w http.ResponseWriter, r *http.Request) {
			dockertest.WriteJSON(w, http.StatusOK, []byte(`[{"Name":"host","Id":"h1","IPAM":{"Config":[]}},{"Name":"x","Id":"x1","IPAM":{"Config":[{"Subnet":"garbage"}]}}]`))
		})
		in := []string{"10.1.2.3", "junk"}
		got := newDaemonClient(t, d).FilterDockerNetworkIPs(context.Background(), in)
		if !reflect.DeepEqual(got, in) {
			t.Errorf("got %v", got)
		}
	})
	t.Run("daemon error returns input unchanged", func(t *testing.T) {
		d := dockertest.New(t, "1.52")
		d.Handle("GET /networks", func(w http.ResponseWriter, r *http.Request) {
			dockertest.WriteError(w, http.StatusInternalServerError, "boom")
		})
		in := []string{"172.17.0.1"}
		got := newDaemonClient(t, d).FilterDockerNetworkIPs(context.Background(), in)
		if !reflect.DeepEqual(got, in) {
			t.Errorf("got %v", got)
		}
	})
	t.Run("everything filtered yields nil", func(t *testing.T) {
		d := dockertest.NewEngine(t, dockertest.Docker29)
		got := newDaemonClient(t, d).FilterDockerNetworkIPs(context.Background(), []string{"172.17.0.1"})
		if got != nil {
			t.Errorf("got %#v, want nil", got)
		}
	})
}
