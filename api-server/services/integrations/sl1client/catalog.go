package sl1client

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// MetricDef is one metric SL1 collects in an organization: a presentation of a
// Dynamic Application aligned to at least one of its devices. Label is the
// presentation's name as SL1 shows it ("CPU Overall Usage %"), the same string the
// device performance index calls presname. AppID and PresentationID are GraphQL
// ids (hex), not the numeric ids of the REST data URIs.
type MetricDef struct {
	AppID          string
	AppName        string
	PresentationID string
	Label          string
	Units          string
}

// SL1's own metric list for a set of devices. One call per organization; on SL1
// 12.3.14 it answered 604 Dynamic Application metrics for 294 devices in about
// 5 s. Vitals (Availability, Latency) and collection-label metrics come back in
// the same union and are skipped: the data path reads presentations only.
const (
	metricsQueryOrg = `query($org: ID) {
  metrics(deviceSearch: { organization: { has: { id: { eq: $org } } } }) {
    __typename
    ... on DynamicApplicationMetric { id dynamicApplication { id name } dynamicApplicationPresentation { id info { label units { label } } } }
  }
}`
	metricsQueryAll = `{
  metrics {
    __typename
    ... on DynamicApplicationMetric { id dynamicApplication { id name } dynamicApplicationPresentation { id info { label units { label } } } }
  }
}`
)

// Metrics lists the metrics SL1 collects on the devices of one organization, or
// of every organization when org is "" (the service provider's own account).
//
//	POST /gql {"query": metricsQueryOrg, "variables": {"org": "4"}}
//	-> {"data": {"metrics": [{"__typename": "DynamicApplicationMetric", "id": "…",
//	     "dynamicApplication": {"id": "A295…", "name": "Linux: CPU Performance"},
//	     "dynamicApplicationPresentation": {"id": "0D17…", "info": {"label": "CPU Overall Usage %", "units": {"label": "%"}}}}]}}
func (c Config) Metrics(ctx context.Context, org string) ([]MetricDef, error) {
	query, vars := metricsQueryAll, map[string]any{}
	if org != "" {
		if !isDigits(org) {
			return nil, fmt.Errorf("sl1: organization id %q is not numeric", org)
		}
		query, vars = metricsQueryOrg, map[string]any{"org": org}
	}
	var data struct {
		Metrics []struct {
			Typename string `json:"__typename"`
			App      *struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"dynamicApplication"`
			Presentation *struct {
				ID   string `json:"id"`
				Info *struct {
					Label string `json:"label"`
					Units *struct {
						Label string `json:"label"`
					} `json:"units"`
				} `json:"info"`
			} `json:"dynamicApplicationPresentation"`
		} `json:"metrics"`
	}
	if err := c.graphQL(ctx, "metric list", query, vars, &data); err != nil {
		return nil, err
	}
	out := make([]MetricDef, 0, len(data.Metrics))
	for _, m := range data.Metrics {
		if m.Typename != "DynamicApplicationMetric" || m.App == nil || m.Presentation == nil || m.Presentation.Info == nil {
			continue
		}
		label := strings.TrimSpace(m.Presentation.Info.Label)
		if label == "" {
			continue
		}
		def := MetricDef{AppID: m.App.ID, AppName: strings.TrimSpace(m.App.Name), PresentationID: m.Presentation.ID, Label: label}
		if m.Presentation.Info.Units != nil {
			def.Units = strings.TrimSpace(m.Presentation.Info.Units.Label)
		}
		out = append(out, def)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Label != out[j].Label {
			return out[i].Label < out[j].Label
		}
		return out[i].AppName < out[j].AppName
	})
	return out, nil
}

// DeviceQuery narrows Devices on the SL1 side. Org is required unless the caller
// may see every organization ("" then). AppIDs keeps devices with one of these
// Dynamic Applications aligned (GraphQL app ids, as MetricDef.AppID); Name is an
// exact device name.
type DeviceQuery struct {
	Org    string
	AppIDs []string
	Name   string
}

const devicesQuery = `query($search: DeviceSearch, $first: Int, $after: String) {
  devices(first: $first, after: $after, search: $search) {
    pageInfo { hasNextPage }
    edges { cursor node { id name organization { id } deviceClass { class description } dcmParentDevice { name } dcmRootDevice { name } } }
  }
}`

// Devices lists the devices matching q with their class, parent and root, which
// the REST device record does not carry. At most MaxClusterDevices; the bool says
// the list was cut. Organizations are returned, not checked: callers that scope by
// organization compare every device's OrgID.
//
//	search: {"and": [{"organization": {"has": {"id": {"eq": "4"}}}},
//	                 {"alignedDynamicApplication": {"has": {"dynamicApplication": {"has": {"id": {"in": ["A295…"]}}}}}}]}
//	-> FL1-Linux-01, FL1-Linux-02, FL1-Linux-03, ip-172-31-78-149 (verified on 12.3.14)
func (c Config) Devices(ctx context.Context, q DeviceQuery) ([]ClusterDevice, bool, error) {
	var and []map[string]any
	if q.Org != "" {
		if !isDigits(q.Org) {
			return nil, false, fmt.Errorf("sl1: organization id %q is not numeric", q.Org)
		}
		and = append(and, map[string]any{"organization": map[string]any{"has": map[string]any{"id": map[string]any{"eq": q.Org}}}})
	}
	if len(q.AppIDs) > 0 {
		and = append(and, map[string]any{"alignedDynamicApplication": map[string]any{"has": map[string]any{
			"dynamicApplication": map[string]any{"has": map[string]any{"id": map[string]any{"in": q.AppIDs}}}}}})
	}
	if name := strings.TrimSpace(q.Name); name != "" {
		and = append(and, map[string]any{"name": map[string]any{"eq": name}})
	}

	var (
		out   []ClusterDevice
		after string
	)
	for {
		vars := map[string]any{"first": clusterPageSize}
		if len(and) > 0 {
			vars["search"] = map[string]any{"and": and}
		}
		if after != "" {
			vars["after"] = after
		}
		var data struct {
			Devices struct {
				PageInfo struct {
					HasNextPage bool `json:"hasNextPage"`
				} `json:"pageInfo"`
				Edges []struct {
					Cursor string    `json:"cursor"`
					Node   gqlDevice `json:"node"`
				} `json:"edges"`
			} `json:"devices"`
		}
		if err := c.graphQL(ctx, "device list", devicesQuery, vars, &data); err != nil {
			return nil, false, err
		}
		for _, e := range data.Devices.Edges {
			if len(out) == MaxClusterDevices {
				return out, true, nil
			}
			out = append(out, e.Node.device())
			after = e.Cursor
		}
		if !data.Devices.PageInfo.HasNextPage || len(data.Devices.Edges) == 0 {
			return out, false, nil
		}
	}
}

// graphQL posts one query and decodes its data into out. GraphQL reports a refused
// or invalid query as 200 with errors, which become an error here.
func (c Config) graphQL(ctx context.Context, what, query string, vars map[string]any, out any) error {
	reqBody, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return fmt.Errorf("sl1: building %s query: %w", what, err)
	}
	body, err := c.post(ctx, "/gql", reqBody)
	if err != nil {
		return err
	}
	var resp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("sl1: unexpected %s answer: %w", what, err)
	}
	if len(resp.Errors) > 0 {
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("sl1: %s query refused: %s", what, strings.Join(msgs, "; "))
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return fmt.Errorf("sl1: %s answer has no data", what)
	}
	if err := json.Unmarshal(resp.Data, out); err != nil {
		return fmt.Errorf("sl1: unexpected %s answer: %w", what, err)
	}
	return nil
}
