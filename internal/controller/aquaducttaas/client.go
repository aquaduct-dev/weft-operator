/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package aquaducttaas

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultAPIEndpoint is used when AquaductTaaS.Spec.APIEndpoint is empty.
	// The aquaduct.dev OpenAPI spec (published at
	// https://aquaduct.dev/api/openapi.json) has basePath `/api`, so all
	// requests go to {Endpoint}/api/...
	DefaultAPIEndpoint = "https://aquaduct.dev"
	apiBasePath        = "/api"

	// DefaultAuthzEndpoint is the authz issuer that exchanges the long-lived
	// access token for a short-lived user JWT. Overridable via AUTHZ_ENDPOINT
	// on the operator Deployment. aquaduct.dev's API accepts authz-issued JWTs
	// (its oidcrp verifier points at this issuer).
	DefaultAuthzEndpoint = "https://authz.aquaduct.dev"

	// defaultBastionPort is appended when we build the weft:// connection
	// string from the IP + connection_secret fields aquaduct.dev returns.
	// The OpenAPI spec doesn't expose a port; 9092 matches the fallback in
	// the WeftServer reconciler's status path (reconciler.go's
	// updateWeftServerStatus, where a missing port is defaulted to "9092").
	defaultBastionPort = 9092

	// jwtExpiryGracePeriod is subtracted from a JWT's reported expires_in so
	// we refresh just before the server would reject the cached token. Keeps
	// in-flight requests from racing expiry and generating spurious 401s.
	jwtExpiryGracePeriod = 30 * time.Second
)

// ExternalServer describes a cloud-hosted bastion that aquaduct.dev has
// provisioned on the user's behalf. Each one is mirrored into the cluster as a
// WeftServer with Location=External.
type ExternalServer struct {
	// ID is the opaque identifier aquaduct.dev uses in API paths (e.g. for
	// suspend). Store it on the mirrored WeftServer as an annotation so the
	// deletion path can find it without re-listing.
	ID string

	// Name is the human-friendly name; used as the WeftServer object name.
	Name string

	// IP is the bastion's externally-routable IPv4 address. Surfaced
	// separately from ConnectionString so callers that need just the IP
	// (e.g. the DNSRecord reconciler computing expected A-record
	// targets) don't have to parse the connection URL.
	IP string

	// IPv6 is the bastion's optional externally-routable IPv6 address.
	IPv6 string

	// Location distinguishes "hosted" from "incluster" bastions. Empty is
	// treated as hosted for backwards compatibility.
	Location string

	// ClusterLabel optionally identifies the cluster for an incluster bastion.
	ClusterLabel string

	// ConnectionString is weft://<connection_secret>@<ip>:<port>, ready to
	// drop straight into WeftServer.Spec.ConnectionString.
	ConnectionString string

	// Suspended mirrors database.Bastion.suspended. The AquaductTaaS
	// reconciler skips materializing a WeftServer for suspended bastions
	// (they have no usable IP), but still surfaces them on
	// AquaductTaaS.status.bastions so downstream reconcilers like
	// DNSRecord can fan out only to active bastions.
	Suspended bool
}

// APIClient is the subset of the aquaduct.dev API that the reconciler needs.
// A minimal interface keeps tests simple and lets the operator swap in a
// fake for development without a real aquaduct.dev account.
type APIClient interface {
	// ListExternalServers returns every cloud-hosted WeftServer the caller's
	// token has access to. The token is the long-lived access token from the
	// AquaductTaaS Secret; the implementation exchanges it for a short-lived
	// JWT via /api/auth/token-exchange before calling the bastion endpoints.
	ListExternalServers(ctx context.Context, token string) ([]ExternalServer, error)

	// SuspendServer pauses the bastion identified by `id` via
	// PATCH /api/bastion/{id} with `{"suspended": true}`. Must be idempotent
	// so a retry after a partial failure re-suspends already-suspended
	// servers without error.
	SuspendServer(ctx context.Context, token, id string) error
}

// HTTPAPIClient is the default production APIClient. It talks to the
// aquaduct.dev REST API described in https://aquaduct.dev/api/openapi.json.
//
// Authentication is a two-step exchange: the long-lived access token from the
// AquaductTaaS Secret is swapped at /api/auth/token-exchange for a
// short-lived JWT, and the JWT is what `/api/bastion` actually accepts. JWTs
// are cached in memory and re-minted on 401 (so rotation and expiry are
// self-healing).
type HTTPAPIClient struct {
	Endpoint string
	// AuthzEndpoint is where the long-lived access token is exchanged for a
	// short-lived user JWT (authz's /api/auth/access-token). Defaults to
	// DefaultAuthzEndpoint.
	AuthzEndpoint string
	HTTP          *http.Client

	// Now is the clock used to evaluate JWT expiry. Defaults to time.Now.
	// Tests override this to exercise the expiry-refresh path without sleeping.
	Now func() time.Time

	mu   sync.Mutex
	jwts map[string]cachedJWT // access-token -> cached JWT + expiry
}

// cachedJWT pairs a JWT with the earliest time at which it should be
// considered stale. expiresAt is derived from the /auth/token-exchange
// response's expires_in field minus jwtExpiryGracePeriod.
type cachedJWT struct {
	jwt       string
	expiresAt time.Time
}

// NewHTTPAPIClient constructs an HTTPAPIClient with sensible defaults. Empty
// endpoint/authzEndpoint fall back to DefaultAPIEndpoint / DefaultAuthzEndpoint.
func NewHTTPAPIClient(endpoint, authzEndpoint string) *HTTPAPIClient {
	if endpoint == "" {
		endpoint = DefaultAPIEndpoint
	}
	if authzEndpoint == "" {
		authzEndpoint = DefaultAuthzEndpoint
	}
	return &HTTPAPIClient{
		Endpoint:      endpoint,
		AuthzEndpoint: authzEndpoint,
		HTTP:          http.DefaultClient,
		Now:           time.Now,
		jwts:          map[string]cachedJWT{},
	}
}

type endpointKey struct{}

// WithEndpoint returns a context whose API calls go to endpoint instead of
// the client's default, so one shared client can serve every AquaductTaaS:
// the reconcilers pass each object's spec.apiEndpoint through here. An
// empty endpoint leaves the default in place.
func WithEndpoint(ctx context.Context, endpoint string) context.Context {
	if endpoint == "" {
		return ctx
	}
	return context.WithValue(ctx, endpointKey{}, strings.TrimRight(endpoint, "/"))
}

// endpoint is the API base for this call: the context's override, else the
// client's own Endpoint.
func (c *HTTPAPIClient) endpoint(ctx context.Context) string {
	if e, ok := ctx.Value(endpointKey{}).(string); ok {
		return e
	}
	return c.Endpoint
}

func (c *HTTPAPIClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// apiBastion mirrors the subset of database.Bastion we consume. Fields we
// don't use (created_at, user_id, region, dns, ...) are intentionally omitted.
type apiBastion struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	IP               string `json:"ip"`
	IPv6             string `json:"ipv6,omitempty"`
	Location         string `json:"location,omitempty"`
	ClusterLabel     string `json:"cluster_label,omitempty"`
	ConnectionSecret string `json:"connection_secret"`
	Suspended        bool   `json:"suspended"`
}

// exchangeResponse matches authz's exchangeAccessTokenResponse. authz returns
// both `access_token` and a `token` alias; we read either.
type exchangeResponse struct {
	AccessToken string `json:"access_token"`
	Token       string `json:"token"`
	ExpiresIn   int    `json:"expires_in"`
}

// login exchanges a long-lived authz access token for a short-lived user JWT
// via POST {AuthzEndpoint}/api/auth/access-token. The access token is presented
// as a Bearer credential; authz validates it against its token store and mints
// a JWT carrying the token's pinned scopes. aquaduct.dev's API accepts that JWT
// (its oidcrp verifier trusts the authz issuer). Returns the JWT and the time
// at which the caller should treat it as stale (expires_in minus a grace period).
func (c *HTTPAPIClient) login(ctx context.Context, accessToken string) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.AuthzEndpoint+apiBasePath+"/auth/access-token", nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return "", time.Time{}, fmt.Errorf("authz /auth/access-token returned %d: %s", resp.StatusCode, string(respBody))
	}
	var er exchangeResponse
	if err := json.NewDecoder(resp.Body).Decode(&er); err != nil {
		return "", time.Time{}, fmt.Errorf("decode exchange response: %w", err)
	}
	if er.Token == "" {
		er.Token = er.AccessToken
	}
	if er.Token == "" {
		return "", time.Time{}, fmt.Errorf("authz /auth/access-token returned empty token")
	}

	// A missing / zero / negative expires_in would mean "never expires" — we
	// instead treat it as "expires immediately" so a misbehaving server can't
	// leave us holding a stale JWT forever. The retry-on-401 path still
	// covers outright wrong responses.
	var expiresAt time.Time
	if er.ExpiresIn > 0 {
		expiresAt = c.now().Add(time.Duration(er.ExpiresIn)*time.Second - jwtExpiryGracePeriod)
	}
	return er.Token, expiresAt, nil
}

// getJWT returns a cached JWT for the given access token, minting a new one
// via login() if there isn't one or the cached one is past its expiry. The
// caller must invalidate via clearJWT after a 401 so stale JWTs don't get
// reused forever (belt-and-braces in case the server's expires_in lied).
func (c *HTTPAPIClient) getJWT(ctx context.Context, accessToken string) (string, error) {
	c.mu.Lock()
	if entry, ok := c.jwts[accessToken]; ok && c.now().Before(entry.expiresAt) {
		c.mu.Unlock()
		return entry.jwt, nil
	}
	c.mu.Unlock()

	jwt, expiresAt, err := c.login(ctx, accessToken)
	if err != nil {
		return "", err
	}

	c.mu.Lock()
	c.jwts[accessToken] = cachedJWT{jwt: jwt, expiresAt: expiresAt}
	c.mu.Unlock()
	return jwt, nil
}

func (c *HTTPAPIClient) clearJWT(accessToken string) {
	c.mu.Lock()
	delete(c.jwts, accessToken)
	c.mu.Unlock()
}

// authedRequest runs `build(jwt)` against a fresh JWT; if the response comes
// back 401 the cached JWT is dropped and the call is retried once (so tokens
// rotated on the server heal without human intervention). The returned
// response is the one the caller should Read/Close.
func (c *HTTPAPIClient) authedRequest(
	ctx context.Context,
	accessToken string,
	build func(jwt string) (*http.Request, error),
) (*http.Response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		jwt, err := c.getJWT(ctx, accessToken)
		if err != nil {
			return nil, err
		}
		req, err := build(jwt)
		if err != nil {
			return nil, err
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			resp.Body.Close()
			c.clearJWT(accessToken)
			continue
		}
		return resp, nil
	}
	// Unreachable: the loop either returns or re-iterates; two iterations
	// are the max.
	return nil, fmt.Errorf("unreachable")
}

func (c *HTTPAPIClient) ListExternalServers(ctx context.Context, token string) ([]ExternalServer, error) {
	resp, err := c.authedRequest(ctx, token, func(jwt string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(ctx)+apiBasePath+"/bastion?include_incluster=true", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("aquaduct.dev API returned %d listing bastions: %s", resp.StatusCode, string(body))
	}

	var bastions []apiBastion
	if err := json.NewDecoder(resp.Body).Decode(&bastions); err != nil {
		return nil, fmt.Errorf("decode bastion list: %w", err)
	}

	out := make([]ExternalServer, 0, len(bastions))
	for _, b := range bastions {
		connStr := ""
		if b.Location != BastionLocationInCluster && b.ConnectionSecret != "" {
			connStr = fmt.Sprintf("weft://%s@%s:%d", b.ConnectionSecret, b.IP, defaultBastionPort)
		}
		out = append(out, ExternalServer{
			ID:               b.ID,
			Name:             b.Name,
			IP:               b.IP,
			IPv6:             b.IPv6,
			Location:         b.Location,
			ClusterLabel:     b.ClusterLabel,
			ConnectionString: connStr,
			Suspended:        b.Suspended,
		})
	}
	return out, nil
}

func (c *HTTPAPIClient) SuspendServer(ctx context.Context, token, id string) error {
	body, err := json.Marshal(map[string]any{"suspended": true})
	if err != nil {
		return err
	}
	resp, err := c.authedRequest(ctx, token, func(jwt string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.endpoint(ctx)+apiBasePath+"/bastion/"+id, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("aquaduct.dev API returned %d suspending %q: %s", resp.StatusCode, id, string(respBody))
	}
	return nil
}
