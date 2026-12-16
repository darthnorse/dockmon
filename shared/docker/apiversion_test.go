package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/client"
)

func pingDaemon(t *testing.T, apiVersion string) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if apiVersion != "" {
			w.Header().Set("Api-Version", apiVersion)
		}
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			_, _ = w.Write([]byte("OK"))
			return
		}
		http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost("tcp://" + srv.Listener.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return cli
}

func TestNegotiateAPIVersion_SettlesOnTheDaemonVersion(t *testing.T) {
	for _, tc := range []struct{ daemon, want string }{
		{"1.43", "1.43"},
		{"1.40", "1.40"},
		{"1.99", client.MaxAPIVersion},
		{"", client.MaxAPIVersion},
	} {
		cli := pingDaemon(t, tc.daemon)
		if err := NegotiateAPIVersion(context.Background(), cli); err != nil {
			t.Fatalf("daemon %q: %v", tc.daemon, err)
		}
		if got := cli.ClientVersion(); got != tc.want {
			t.Errorf("daemon %q: ClientVersion = %s, want %s", tc.daemon, got, tc.want)
		}
	}
}

func TestNegotiateAPIVersion_EngineBelowMinimumIsTooOld(t *testing.T) {
	err := NegotiateAPIVersion(context.Background(), pingDaemon(t, "1.39"))
	if !errors.Is(err, ErrEngineTooOld) {
		t.Fatalf("err = %v, want ErrEngineTooOld", err)
	}
	if !strings.Contains(err.Error(), "1.39") || !strings.Contains(err.Error(), client.MinAPIVersion) {
		t.Errorf("error should name both versions: %v", err)
	}
}

func TestNegotiateAPIVersion_UnreachableDaemonIsNotTooOld(t *testing.T) {
	cli, err := client.New(client.WithHost("tcp://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	err = NegotiateAPIVersion(context.Background(), cli)
	if err == nil || errors.Is(err, ErrEngineTooOld) {
		t.Fatalf("err = %v, want a connection error", err)
	}
}
