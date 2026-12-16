package docker

import (
	"context"
	"errors"
	"fmt"

	"github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/versions"
)

// ErrEngineTooOld reports a daemon whose API is below the minimum the client supports.
var ErrEngineTooOld = errors.New("the Docker engine is too old")

// NegotiateAPIVersion settles the client's API version with the daemon, so that checks on
// ClientVersion read the version requests will use. Lazy negotiation hides a too-old engine
// behind "client version is too new" on every request; this names it.
func NegotiateAPIVersion(ctx context.Context, cli client.APIClient) error {
	ping, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
	if err == nil {
		return nil
	}
	if ping.APIVersion != "" && versions.LessThan(ping.APIVersion, client.MinAPIVersion) {
		return fmt.Errorf("%w: it serves API %s and DockMon needs %s or later (Docker 19.03+)",
			ErrEngineTooOld, ping.APIVersion, client.MinAPIVersion)
	}
	return fmt.Errorf("connect to Docker: %w", err)
}
