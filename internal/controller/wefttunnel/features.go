/*
features.go asks a weft server which protocol features it supports, through
its unauthenticated /version endpoint. The tunnel pool needs "replica": a
server without it refuses a second client for a tunnel name.

Answers are cached. A probe that fails (server restarting, network blip) is
"unknown", never "unsupported", so a bastion restart cannot make the operator
tear its tunnel pools down and fall back to per-tunnel Deployments.
*/
package wefttunnel

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"
)

// ReplicaFeature is the /version feature a server lists when tunnels may be
// served by several --replica clients.
const ReplicaFeature = "replica"

// FeatureChecker reports whether the server behind a connection string
// supports a feature. known is false when the server could not be asked.
type FeatureChecker interface {
	Supports(ctx context.Context, connectionString, feature string) (supported, known bool)
}

// HTTPFeatureChecker queries /version and caches each answer for TTL.
type HTTPFeatureChecker struct {
	TTL    time.Duration
	Client *http.Client

	mu    sync.Mutex
	cache map[string]featureEntry
}

type featureEntry struct {
	features []string
	at       time.Time
}

// NewHTTPFeatureChecker returns a checker with a short timeout. TLS is not
// verified: weft servers use self-signed control-plane certificates and
// /version carries no secrets.
func NewHTTPFeatureChecker(ttl time.Duration) *HTTPFeatureChecker {
	return &HTTPFeatureChecker{
		TTL: ttl,
		Client: &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec // see doc comment
		},
		cache: make(map[string]featureEntry),
	}
}

// versionURL returns https://host:port/version for a weft:// connection string.
func versionURL(connectionString string) (string, error) {
	u, err := url.Parse(connectionString)
	if err != nil {
		return "", err
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("connection string has no host")
	}
	host := u.Host
	if u.Port() == "" {
		host += ":9092"
	}
	return "https://" + host + "/version", nil
}

// Supports implements FeatureChecker.
func (c *HTTPFeatureChecker) Supports(ctx context.Context, connectionString, feature string) (bool, bool) {
	vurl, err := versionURL(connectionString)
	if err != nil {
		return false, false
	}
	c.mu.Lock()
	e, ok := c.cache[vurl]
	c.mu.Unlock()
	if ok && time.Since(e.at) < c.TTL {
		return slices.Contains(e.features, feature), true
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, vurl, nil)
	if err != nil {
		return false, false
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		if ok {
			return slices.Contains(e.features, feature), true
		}
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if ok {
			return slices.Contains(e.features, feature), true
		}
		return false, false
	}
	var body struct {
		Features []string `json:"features"`
	}
	// Servers older than the features list answer {"commit","date"} only:
	// decoding succeeds with no features, which is the right answer.
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false, false
	}
	c.mu.Lock()
	c.cache[vurl] = featureEntry{features: body.Features, at: time.Now()}
	c.mu.Unlock()
	return slices.Contains(body.Features, feature), true
}
