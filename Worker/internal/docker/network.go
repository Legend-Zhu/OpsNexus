package docker

import (
	"context"
)

// Network is a docker network (swarm overlay or bridge) — the ID→name map
// reverse-translate needs to render NetworkAttachmentConfig targets as names.
type Network struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	Scope string `json:"Scope,omitempty"`
}

// ListNetworks returns all networks known to the daemon (swarm-scoped
// overlays plus local bridges; the caller filters as needed).
func (c *httpClient) ListNetworks(ctx context.Context) ([]Network, error) {
	var out []Network
	if err := c.getJSON(ctx, "/networks", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}
