package update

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
	"github.com/moby/moby/client/pkg/versions"
)

// lastAPIWithConfigMAC is the last API version whose inspect reports Config.MacAddress. Only a
// configured MAC is reported there; the endpoint MAC is the runtime one either way.
const lastAPIWithConfigMAC = "1.51"

// readConfiguredMAC returns the MAC the container was created with, or nil when Docker assigned it.
// Above API 1.51 inspect no longer says, so the container is inspected again at 1.51.
func readConfiguredMAC(ctx context.Context, cli *client.Client, inspect client.ContainerInspectResult) (network.HardwareAddr, error) {
	raw := inspect.Raw
	if versions.GreaterThan(cli.ClientVersion(), lastAPIWithConfigMAC) {
		pinned, err := clientOverDialer(cli, lastAPIWithConfigMAC, nil)
		if err != nil {
			return nil, err
		}
		defer pinned.Close()
		result, err := pinned.ContainerInspect(ctx, inspect.Container.ID, client.ContainerInspectOptions{})
		if err != nil {
			return nil, fmt.Errorf("inspect at API %s: %w", lastAPIWithConfigMAC, err)
		}
		raw = result.Raw
	}
	var body struct {
		Config struct {
			MacAddress network.HardwareAddr
		}
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("decode inspect: %w", err)
	}
	return body.Config.MacAddress, nil
}

// createWithTopLevelMAC creates a container on a daemon below API 1.44, which ignores endpoint
// MACs and reads only the top-level MacAddress that the typed API no longer has.
func createWithTopLevelMAC(ctx context.Context, cli *client.Client, opts client.ContainerCreateOptions, mac network.HardwareAddr) (client.ContainerCreateResult, error) {
	legacy, err := clientOverDialer(cli, cli.ClientVersion(), func(base http.RoundTripper) http.RoundTripper {
		return topLevelMACTransport{base: base, mac: mac.String()}
	})
	if err != nil {
		return client.ContainerCreateResult{}, err
	}
	defer legacy.Close()
	return legacy.ContainerCreate(ctx, opts)
}

// clientOverDialer returns a client at a fixed API version that reaches the daemon through cli's
// own connection setup (socket, TLS), so it needs none of cli's options.
func clientOverDialer(cli *client.Client, apiVersion string, wrap func(http.RoundTripper) http.RoundTripper) (*client.Client, error) {
	dial := cli.Dialer()
	if hostURL, err := client.ParseHostURL(cli.DaemonHost()); err == nil && hostURL.Scheme == "http" {
		// The client's raw dialer only knows socket schemes.
		dial = func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", hostURL.Host)
		}
	}
	var transport http.RoundTripper = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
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

type topLevelMACTransport struct {
	base http.RoundTripper
	mac  string
}

func (t topLevelMACTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/containers/create") || req.Body == nil {
		return t.base.RoundTrip(req)
	}
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	body, err = withTopLevelMAC(body, t.mac)
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	req.ContentLength = int64(len(body))
	return t.base.RoundTrip(req)
}

func withTopLevelMAC(body []byte, mac string) ([]byte, error) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, fmt.Errorf("decode create request: %w", err)
	}
	encodedMAC, err := json.Marshal(mac)
	if err != nil {
		return nil, err
	}
	request["MacAddress"] = encodedMAC
	return json.Marshal(request)
}
