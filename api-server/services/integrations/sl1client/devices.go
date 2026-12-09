package sl1client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Device is one SL1 device, as far as Nudgebee needs it.
type Device struct {
	ID    string
	Name  string
	IP    string
	OrgID string
}

// DeviceFilter narrows a device list on the SL1 side. Name is an exact match
// (SL1 compares it case-insensitively); NameContains a substring; IP the device's
// primary IP. Verified on SL1 12.3.14: filter.name, filter.name.contains,
// filter.ip and filter.organization.
type DeviceFilter struct {
	Org          string
	Name         string
	NameContains string
	IP           string
	Limit        int
	Offset       int
}

// MaxDeviceLimit bounds one device page.
const MaxDeviceLimit = 500

// DevicePage is one page of a device list and the number SL1 matched in all.
type DevicePage struct {
	Devices      []Device
	TotalMatched int
}

// ListDevices reads one page of devices matching f, sorted by name.
//
// SL1 is asked for the organization filter, but its answer is not taken on trust:
// every device carries its own organization, and callers that scope by
// organization must compare it (see Device.OrgID). With extended_fetch the
// result is a map from device URI to the device record:
//
//	GET /api/device?extended_fetch=1&filter.organization=4&limit=100
//	-> {"total_matched": 294, "result_set": {"/api/device/1294": {"name": "FL1-Linux-02",
//	     "ip": "172.31.75.58", "organization": "/api/organization/4", ...}}}
func (c Config) ListDevices(ctx context.Context, f DeviceFilter) (DevicePage, error) {
	limit := f.Limit
	if limit <= 0 || limit > MaxDeviceLimit {
		limit = MaxDeviceLimit
	}
	q := url.Values{
		"extended_fetch": {"1"},
		"limit":          {strconv.Itoa(limit)},
	}
	if f.Offset > 0 {
		q.Set("offset", strconv.Itoa(f.Offset))
	}
	if f.Org != "" {
		if !isDigits(f.Org) {
			return DevicePage{}, fmt.Errorf("sl1: organization id %q is not numeric", f.Org)
		}
		q.Set("filter.organization", f.Org)
	}
	if name := strings.TrimSpace(f.Name); name != "" {
		q.Set("filter.name", name)
	}
	if part := strings.TrimSpace(f.NameContains); part != "" {
		q.Set("filter.name.contains", part)
	}
	if ip := strings.TrimSpace(f.IP); ip != "" {
		q.Set("filter.ip", ip)
	}
	body, err := c.get(ctx, "/api/device", q)
	if err != nil {
		return DevicePage{}, err
	}
	return parseDevicePage(body)
}

type rawDevice struct {
	Name         string `json:"name"`
	IP           string `json:"ip"`
	Organization string `json:"organization"`
}

var (
	deviceURI = regexp.MustCompile(`^/api/device/(\d+)$`)
	orgURI    = regexp.MustCompile(`^/api/organization/(\d+)$`)
)

func parseDevicePage(body []byte) (DevicePage, error) {
	var parsed struct {
		TotalMatched json.Number          `json:"total_matched"`
		ResultSet    map[string]rawDevice `json:"result_set"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return DevicePage{}, fmt.Errorf("sl1: device list is not the expected JSON")
	}
	page := DevicePage{Devices: make([]Device, 0, len(parsed.ResultSet))}
	for uri, d := range parsed.ResultSet {
		m := deviceURI.FindStringSubmatch(uri)
		if m == nil {
			continue
		}
		page.Devices = append(page.Devices, Device{
			ID:    m[1],
			Name:  strings.TrimSpace(d.Name),
			IP:    strings.TrimSpace(d.IP),
			OrgID: OrganizationID(d.Organization),
		})
	}
	sort.Slice(page.Devices, func(i, j int) bool {
		if page.Devices[i].Name != page.Devices[j].Name {
			return page.Devices[i].Name < page.Devices[j].Name
		}
		return page.Devices[i].ID < page.Devices[j].ID
	})
	if n, err := parsed.TotalMatched.Int64(); err == nil {
		page.TotalMatched = int(n)
	} else {
		page.TotalMatched = len(page.Devices)
	}
	return page, nil
}

// OrganizationID reads the id out of an organization URI ("/api/organization/4"),
// or "" for anything else. Exact: "/api/organization/41" is 41, never 4.
func OrganizationID(uri string) string {
	if m := orgURI.FindStringSubmatch(strings.TrimSpace(uri)); m != nil {
		return m[1]
	}
	return ""
}
