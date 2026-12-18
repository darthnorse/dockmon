package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// PinnedClient returns a client at a fixed API version that reaches the daemon through cli's own
// connection setup (socket, TLS), so it needs none of cli's options. wrap, if set, wraps its
// transport. Close it after use.
func PinnedClient(cli *client.Client, apiVersion string, wrap func(http.RoundTripper) http.RoundTripper) (*client.Client, error) {
	dial := cli.Dialer()
	if hostURL, err := client.ParseHostURL(cli.DaemonHost()); err == nil && hostURL.Scheme == "http" {
		// The client's raw dialer only knows socket schemes.
		dial = func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", hostURL.Host)
		}
	}
	var transport http.RoundTripper = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		// Close cannot reach a wrapped transport's idle connections.
		DisableKeepAlives: true,
	}
	if wrap != nil {
		transport = wrap(transport)
	}
	pinned, err := client.New(
		client.WithHost(cli.DaemonHost()),
		client.WithHTTPClient(&http.Client{Transport: transport}),
		client.WithAPIVersion(apiVersion),
	)
	if err != nil {
		return nil, fmt.Errorf("client for API %s: %w", apiVersion, err)
	}
	return pinned, nil
}

// FirstAPIWithEndpointMAC is the first API version whose create honours a MAC on an endpoint.
const FirstAPIWithEndpointMAC = "1.44"

// LegacyMACClient returns a client for a daemon below API 1.44, which ignores endpoint MACs and
// reads only the top-level MacAddress that the typed API no longer has. Its create requests carry
// mac there or, when mac is nil, the MAC of the endpoint on the network HostConfig.NetworkMode
// names, else the one serviceMACs holds for the request's compose service. That is what compose
// v2 and the old SDK sent.
func LegacyMACClient(cli *client.Client, mac network.HardwareAddr, serviceMACs map[string]network.HardwareAddr) (*client.Client, error) {
	return PinnedClient(cli, cli.ClientVersion(), func(base http.RoundTripper) http.RoundTripper {
		return legacyMACTransport{base: base, mac: mac, serviceMACs: serviceMACs}
	})
}

const composeServiceLabel = "com.docker.compose.service"

type legacyMACTransport struct {
	base        http.RoundTripper
	mac         network.HardwareAddr
	serviceMACs map[string]network.HardwareAddr
}

func (t legacyMACTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/containers/create") || req.Body == nil {
		return t.base.RoundTrip(req)
	}
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	body, err = withTopLevelMAC(body, t.mac, t.serviceMACs)
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	req.ContentLength = int64(len(body))
	return t.base.RoundTrip(req)
}

func withTopLevelMAC(body []byte, mac network.HardwareAddr, serviceMACs map[string]network.HardwareAddr) ([]byte, error) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, fmt.Errorf("decode create request: %w", err)
	}
	if len(mac) == 0 {
		var settings struct {
			Labels           map[string]string
			HostConfig       struct{ NetworkMode string }
			NetworkingConfig struct {
				EndpointsConfig map[string]struct{ MacAddress network.HardwareAddr }
			}
		}
		if err := json.Unmarshal(body, &settings); err != nil {
			return nil, fmt.Errorf("decode create request: %w", err)
		}
		mac = settings.NetworkingConfig.EndpointsConfig[settings.HostConfig.NetworkMode].MacAddress
		if len(mac) == 0 {
			mac = serviceMACs[settings.Labels[composeServiceLabel]]
		}
		if len(mac) == 0 {
			return body, nil
		}
	}
	encoded, err := json.Marshal(mac.String())
	if err != nil {
		return nil, err
	}
	request["MacAddress"] = encoded
	return json.Marshal(request)
}
