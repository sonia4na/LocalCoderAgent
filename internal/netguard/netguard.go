// Package netguard enforces lca's offline guarantee: model traffic may only reach loopback, and the
// downloader may only reach an allow-list of hosts (and nothing at all in offline mode).
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// ErrOffline is returned for any download attempted while offline mode is on.
var ErrOffline = errors.New("offline mode is on; this action needs the internet (run without --offline / LCA_OFFLINE)")

// AllowedHosts are the only domains lca will download from (suffix match on a dot boundary).
var AllowedHosts = []string{
	"github.com",
	"githubusercontent.com",
	"huggingface.co",
	"hf.co",
	"go.dev",
}

// HostAllowed reports whether host (no port) is on the allow-list.
func HostAllowed(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, h := range AllowedHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// LoopbackClient returns an HTTP client whose dialer refuses every non-loopback address.
// It is the only client the agent uses to talk to the model.
func LoopbackClient() *http.Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				return nil, fmt.Errorf("blocked: %s is not a loopback address", host)
			}
			return d.DialContext(ctx, network, addr)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 90 * time.Second,
	}}
}

// DownloadClient returns a client that only follows requests to allow-listed hosts over HTTPS.
// With offline=true every request fails with ErrOffline before any connection is made.
func DownloadClient(offline bool) *http.Client {
	return &http.Client{
		Transport: &guardTransport{offline: offline, next: http.DefaultTransport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			return checkURL(req)
		},
	}
}

type guardTransport struct {
	offline bool
	next    http.RoundTripper
}

func (g *guardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if g.offline {
		return nil, ErrOffline
	}
	if err := checkURL(req); err != nil {
		return nil, err
	}
	return g.next.RoundTrip(req)
}

func checkURL(req *http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("blocked: %s is not https", req.URL.Redacted())
	}
	if !HostAllowed(req.URL.Hostname()) {
		return fmt.Errorf("blocked: host %s is not on the download allow-list", req.URL.Hostname())
	}
	return nil
}
