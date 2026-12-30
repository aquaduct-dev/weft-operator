// incluster.go — HTTPAPIClient methods and narrow interface for registering,
// heartbeating, and deregistering self-hosted in-cluster bastions against
// aquaduct.dev (/api/bastion/incluster).
package aquaducttaas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

const (
	// BastionLocationHosted identifies a cloud-hosted bastion managed by
	// aquaduct.dev (mirrored into the cluster as an External WeftServer).
	BastionLocationHosted = "hosted"
	// BastionLocationInCluster identifies a self-hosted in-cluster bastion
	// (Internal WeftServer registered for Cloudflare DNS management).
	BastionLocationInCluster = "incluster"
)

// InClusterBastionRequest is the payload sent to PUT /api/bastion/incluster.
type InClusterBastionRequest struct {
	ClientID     string `json:"client_id"`
	Name         string `json:"name"`
	ClusterLabel string `json:"cluster_label,omitempty"`
	IP           string `json:"ip,omitempty"`
	IPv6         string `json:"ipv6,omitempty"`
	Suspended    bool   `json:"suspended,omitempty"`
}

// InClusterBastionResponse is the response returned by PUT /api/bastion/incluster.
type InClusterBastionResponse struct {
	ID                string            `json:"id"`
	ClientID          string            `json:"client_id"`
	Name              string            `json:"name"`
	ClusterLabel      string            `json:"cluster_label,omitempty"`
	Location          string            `json:"location"`
	Status            string            `json:"status"`
	IP                string            `json:"ip"`
	IPv6              string            `json:"ipv6,omitempty"`
	Suspended         bool              `json:"suspended"`
	IPChanged         bool              `json:"ip_changed,omitempty"`
	ReconciledDomains []string          `json:"reconciled_domains,omitempty"`
	ReconcileErrors   map[string]string `json:"reconcile_errors,omitempty"`
}

// InClusterBastionAPIClient is the narrow client interface used by
// WeftServerReconciler to register, heartbeat, and deregister Internal
// WeftServers with aquaduct.dev.
type InClusterBastionAPIClient interface {
	// UpsertInClusterBastion registers or heartbeats an in-cluster bastion
	// via PUT /api/bastion/incluster, returning its stable bastion ID.
	UpsertInClusterBastion(ctx context.Context, token string, req InClusterBastionRequest) (*InClusterBastionResponse, error)

	// DeleteInClusterBastion deregisters an in-cluster bastion via
	// DELETE /api/bastion/incluster/{id}. A 404 is treated as idempotent
	// success.
	DeleteInClusterBastion(ctx context.Context, token, id string) error
}

// UpsertInClusterBastion calls PUT /api/bastion/incluster using the shared
// access-token -> JWT exchange flow.
func (c *HTTPAPIClient) UpsertInClusterBastion(ctx context.Context, token string, payload InClusterBastionRequest) (*InClusterBastionResponse, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	resp, err := c.authedRequest(ctx, token, func(jwt string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.endpoint(ctx)+apiBasePath+"/bastion/incluster", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("aquaduct.dev API returned %d upserting in-cluster bastion %q: %s", resp.StatusCode, payload.Name, string(respBody))
	}

	var out InClusterBastionResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode in-cluster bastion response: %w", err)
	}
	if out.ID == "" {
		return nil, fmt.Errorf("aquaduct.dev API returned empty bastion id for %q", payload.Name)
	}
	return &out, nil
}

// DeleteInClusterBastion calls DELETE /api/bastion/incluster/{id}. Returns nil
// on 2xx or 404 (already deleted).
func (c *HTTPAPIClient) DeleteInClusterBastion(ctx context.Context, token, id string) error {
	resp, err := c.authedRequest(ctx, token, func(jwt string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.endpoint(ctx)+apiBasePath+"/bastion/incluster/"+url.PathEscape(id), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("aquaduct.dev API returned %d deleting in-cluster bastion %q: %s", resp.StatusCode, id, string(respBody))
	}
	return nil
}
