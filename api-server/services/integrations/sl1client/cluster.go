package sl1client

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// ClusterDevice is one device as SL1's GraphQL describes it: a device of a
// Kubernetes cluster (read by ClusterDevices) or any device of an organization
// (read by Devices). Class is the device class ("Kubernetes", "VMware", "Linux"),
// Kind its description ("Cluster", "Deployment", "Virtual Machine", "Ubuntu"),
// Parent the name of the device it hangs under (a controller's namespace) and Root
// the top of its hierarchy (a Kubernetes cluster, a vCenter). Root is set by
// Devices only.
type ClusterDevice struct {
	ID     string
	Name   string
	Class  string
	Kind   string
	Parent string
	Root   string
	OrgID  string
}

// Cluster is a cluster's root device and every device under it.
type Cluster struct {
	Root    ClusterDevice
	Devices []ClusterDevice
	// Truncated is set when the cluster had more than MaxClusterDevices devices.
	Truncated bool
}

// MaxClusterDevices bounds one cluster read.
const MaxClusterDevices = 2000

const clusterPageSize = 500

// The hierarchy is only readable through GraphQL: the REST device record's
// component_* fields come back null and filter.root_device is ignored. Verified
// on SL1 12.3.14; paging is by edge cursor (PageInfo has no endCursor).
const clusterQuery = `query($id: ID!, $first: Int, $after: String) {
  root: device(id: $id) { id name organization { id } deviceClass { class description } }
  devices(first: $first, after: $after, search: { componentRoot: { has: { id: { eq: $id } } } }) {
    pageInfo { hasNextPage }
    edges { cursor node { id name organization { id } deviceClass { class description } dcmParentDevice { name } } }
  }
}`

type gqlDevice struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Organization *struct {
		ID string `json:"id"`
	} `json:"organization"`
	DeviceClass *struct {
		Class       string `json:"class"`
		Description string `json:"description"`
	} `json:"deviceClass"`
	Parent *struct {
		Name string `json:"name"`
	} `json:"dcmParentDevice"`
	Root *struct {
		Name string `json:"name"`
	} `json:"dcmRootDevice"`
}

func (d gqlDevice) device() ClusterDevice {
	out := ClusterDevice{ID: d.ID, Name: d.Name}
	if d.Organization != nil {
		out.OrgID = d.Organization.ID
	}
	if d.DeviceClass != nil {
		out.Class, out.Kind = d.DeviceClass.Class, d.DeviceClass.Description
	}
	if d.Parent != nil {
		out.Parent = d.Parent.Name
	}
	if d.Root != nil {
		out.Root = d.Root.Name
	}
	return out
}

// ClusterDevices reads a Kubernetes cluster's root device and every device under it.
//
//	POST /gql {"query": clusterQuery, "variables": {"id": "424", "first": 500}}
//	-> {"data": {"root": {"id": "424", "name": "FL1-Open-Telemetry-Website",
//	     "organization": {"id": "4"}, "deviceClass": {"class": "Kubernetes", "description": "Cluster"}},
//	   "devices": {"pageInfo": {"hasNextPage": false}, "edges": [{"cursor": "…", "node": {"id": "446",
//	     "name": "cart", "deviceClass": {"description": "Deployment"}, "dcmParentDevice": {"name": "default"}, …}}]}}}
//
// Organizations are returned, not checked: callers that scope by organization
// compare every device's OrgID, the root's included.
func (c Config) ClusterDevices(ctx context.Context, clusterID string) (Cluster, error) {
	if !isDigits(clusterID) {
		return Cluster{}, fmt.Errorf("sl1: cluster device id %q is not numeric", clusterID)
	}
	var (
		out   Cluster
		after string
	)
	for {
		vars := map[string]any{"id": clusterID, "first": clusterPageSize}
		if after != "" {
			vars["after"] = after
		}
		reqBody, err := json.Marshal(map[string]any{"query": clusterQuery, "variables": vars})
		if err != nil {
			return Cluster{}, fmt.Errorf("sl1: building cluster query: %w", err)
		}
		body, err := c.post(ctx, "/gql", reqBody)
		if err != nil {
			return Cluster{}, err
		}
		var resp struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
			Data struct {
				Root    *gqlDevice `json:"root"`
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
			return Cluster{}, fmt.Errorf("sl1: unexpected cluster answer: %w", err)
		}
		if len(resp.Errors) > 0 {
			msgs := make([]string, 0, len(resp.Errors))
			for _, e := range resp.Errors {
				msgs = append(msgs, e.Message)
			}
			return Cluster{}, fmt.Errorf("sl1: cluster query refused: %s", strings.Join(msgs, "; "))
		}
		if after == "" {
			if resp.Data.Root == nil {
				return Cluster{}, fmt.Errorf("sl1: no SL1 device %s", clusterID)
			}
			out.Root = resp.Data.Root.device()
		}
		for _, e := range resp.Data.Devices.Edges {
			if len(out.Devices) == MaxClusterDevices {
				out.Truncated = true
				return out, nil
			}
			out.Devices = append(out.Devices, e.Node.device())
			after = e.Cursor
		}
		if !resp.Data.Devices.PageInfo.HasNextPage || len(resp.Data.Devices.Edges) == 0 {
			return out, nil
		}
	}
}
