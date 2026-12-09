package sl1client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Organization is one SL1 organization the user can see.
type Organization struct {
	ID   string
	Name string
}

// MaxOrganizations bounds one organization listing.
const MaxOrganizations = 1000

// Organizations lists the organizations the SL1 user can see, by name. It reads
// the plain link list: a view-only user may not use extended_fetch on
// /api/organization (NOT_ALLOWED on SL1 12.3.14), but the link list carries the
// name as each link's description.
//
//	GET /api/organization?limit=1000&hide_filterinfo=1
//	-> [{"URI": "/api/organization/4", "description": "Fastlane"}]
func (c Config) Organizations(ctx context.Context) ([]Organization, error) {
	query := url.Values{"limit": {fmt.Sprint(MaxOrganizations)}, "hide_filterinfo": {"1"}}
	body, err := c.get(ctx, "/api/organization", query)
	if err != nil {
		return nil, err
	}
	var links []struct {
		URI         string `json:"URI"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(body, &links); err != nil {
		return nil, fmt.Errorf("sl1: unexpected organization list: %w", err)
	}
	out := make([]Organization, 0, len(links))
	for _, l := range links {
		id := OrganizationID(l.URI)
		if id == "" {
			continue
		}
		name := strings.TrimSpace(l.Description)
		if name == "" {
			name = "Organization " + id
		}
		out = append(out, Organization{ID: id, Name: name})
	}
	return out, nil
}

// clustersQuery finds cluster devices of every PowerPack. SL1 12.3.14 ignores a
// second field in the same deviceClass filter (class and description together
// return every Kubernetes device), so the class is checked here instead.
const clustersQuery = `query($first: Int, $after: String) {
  devices(first: $first, after: $after, search: { deviceClass: { has: { description: { eq: "Cluster" } } } }) {
    pageInfo { hasNextPage }
    edges { cursor node { id name organization { id } deviceClass { class description } } }
  }
}`

// KubernetesClusters lists the Kubernetes cluster devices the SL1 user can see,
// for choosing an account's cluster. Their organizations are returned, not
// checked.
func (c Config) KubernetesClusters(ctx context.Context) ([]ClusterDevice, error) {
	var (
		out   []ClusterDevice
		after string
	)
	for page := 1; ; page++ {
		vars := map[string]any{"first": clusterPageSize}
		if after != "" {
			vars["after"] = after
		}
		reqBody, err := json.Marshal(map[string]any{"query": clustersQuery, "variables": vars})
		if err != nil {
			return nil, fmt.Errorf("sl1: building clusters query: %w", err)
		}
		body, err := c.post(ctx, "/gql", reqBody)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
			Data struct {
				Devices struct {
					PageInfo struct {
						HasNextPage bool `json:"hasNextPage"`
					} `json:"pageInfo"`
					Edges []struct {
						Cursor string    `json:"cursor"`
						Node   gqlDevice `json:"node"`
					} `json:"edges"`
				} `json:"devices"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("sl1: unexpected clusters answer: %w", err)
		}
		if len(resp.Errors) > 0 {
			msgs := make([]string, 0, len(resp.Errors))
			for _, e := range resp.Errors {
				msgs = append(msgs, e.Message)
			}
			return nil, fmt.Errorf("sl1: clusters query refused: %s", strings.Join(msgs, "; "))
		}
		for _, e := range resp.Data.Devices.Edges {
			d := e.Node.device()
			if d.Class == "Kubernetes" && d.Kind == "Cluster" {
				out = append(out, d)
			}
			after = e.Cursor
		}
		if !resp.Data.Devices.PageInfo.HasNextPage || len(resp.Data.Devices.Edges) == 0 || page*clusterPageSize >= MaxClusterDevices {
			return out, nil
		}
	}
}
