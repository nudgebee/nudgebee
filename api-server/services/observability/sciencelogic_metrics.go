package observability

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"
)

// SL1MetricSource reads ScienceLogic SL1 (Skylar One) device metrics for one
// account, within the SL1 organizations that account may see.
//
// Its metrics are SL1's own presentation names, as SL1's metric list returns them,
// and a query is one selector on one device, written like a PromQL series
// selector with exact matches only and no functions:
//
//	CPU Overall Usage %{device="web-01"}
//	CPU Utilization{device="cart", parent_device="default", device_class="Deployment"}
//	sl1{device="web-01", app="Linux: CPU Performance", presentation="CPU Overall Usage %"}
//
// The metric name is everything before the first "{". The sl1{…} form names the
// presentation as a label and stays for Nubi's tools. device is an exact SL1
// device name; parent_device, root_device and device_class (SL1's device class
// description) tell apart devices that share a name, such as one Deployment name
// in two namespaces; app narrows a presentation name that several Dynamic
// Applications share. Anything else, including ordinary PromQL from a dashboard,
// is refused by name rather than answered wrongly.
type SL1MetricSource struct{}

const (
	sl1MetricName        = "sl1"
	sl1MaxQueryKeys      = 4
	sl1MaxRawWindow      = 24 * time.Hour
	sl1DeviceCacheTTL    = 60 * time.Second
	sl1MaxSuggestions    = 5
	sl1LabelDevice       = "device"
	sl1LabelApp          = "app"
	sl1LabelPresentation = "presentation"
	sl1LabelParent       = "parent_device"
	sl1LabelRoot         = "root_device"
	sl1LabelClass        = "device_class"
)

// ErrSL1NoContainerMetrics refuses jobs that need per-pod or per-container
// series. SL1 models a workload as one device with totals, so rightsizing and
// volume analysis would run and find nothing; they are refused with this reason.
var ErrSL1NoContainerMetrics = errors.New("ScienceLogic SL1 has no per-pod or per-container metrics, so rightsizing and volume analysis cannot run on an account whose metrics provider is SL1")

// RightsizingUnsupported returns ErrSL1NoContainerMetrics for SL1, nil otherwise.
func RightsizingUnsupported(provider string) error {
	switch provider {
	case "sciencelogic":
		return ErrSL1NoContainerMetrics
	case "site24x7":
		return ErrS247NoContainerMetrics
	}
	return nil
}

// ErrS247NoContainerMetrics refuses rightsizing on Site24x7: it monitors servers,
// not pods or containers.
var ErrS247NoContainerMetrics = errors.New("Site24x7 monitors servers, not Kubernetes containers, so it cannot drive rightsizing")

var errSL1NotSelector = errors.New(`ScienceLogic SL1 answers one selector on one device, e.g. CPU Overall Usage %{device="web-01"} or sl1{device="web-01", presentation="CPU Overall Usage %"}; PromQL is not supported`)

// A bare name that starts like a PromQL function call ("sum(", "rate(") is
// PromQL. SL1 presentation names start with a capital and put a space before any
// parenthesis ("Load Average (5 min)").
var sl1PromQLCall = regexp.MustCompile(`^[a-z_][a-z0-9_]*\(`)

// sl1Selector is a parsed selector. Metric is "sl1" or a native presentation name;
// for the native form Presentation is that name.
type sl1Selector struct {
	Metric       string
	Device       string
	App          string
	Presentation string
	Parent       string
	Root         string
	Class        string
}

func (s sl1Selector) native() bool { return s.Metric != "" && s.Metric != sl1MetricName }

func (s sl1Selector) String() string {
	var parts []string
	add := func(label, value string) {
		if value != "" {
			parts = append(parts, fmt.Sprintf("%s=%q", label, value))
		}
	}
	add(sl1LabelDevice, s.Device)
	add(sl1LabelApp, s.App)
	if !s.native() {
		add(sl1LabelPresentation, s.Presentation)
	}
	add(sl1LabelParent, s.Parent)
	add(sl1LabelRoot, s.Root)
	add(sl1LabelClass, s.Class)
	name := s.Metric
	if name == "" {
		name = sl1MetricName
	}
	return name + "{" + strings.Join(parts, ", ") + "}"
}

// set fills one label, refusing a label SL1 does not have and a second,
// different value for the same label.
func (s *sl1Selector) set(label, value string) error {
	var field *string
	switch label {
	case sl1LabelDevice:
		field = &s.Device
	case sl1LabelApp:
		field = &s.App
	case sl1LabelParent:
		field = &s.Parent
	case sl1LabelRoot:
		field = &s.Root
	case sl1LabelClass:
		field = &s.Class
	case sl1LabelPresentation:
		if s.native() {
			if value != s.Metric {
				return fmt.Errorf("sl1 selector: presentation %q differs from the metric %q; the metric name is the presentation", value, s.Metric)
			}
			return nil
		}
		field = &s.Presentation
	default:
		return fmt.Errorf("sl1 selector: unknown label %q; SL1 labels are device, app, parent_device, root_device and device_class (and presentation in sl1{…})", label)
	}
	if *field != "" && *field != value {
		return fmt.Errorf("sl1 selector: %s is given twice with different values (%q, %q)", label, *field, value)
	}
	*field = value
	return nil
}

// withMatchers adds the Builder's label filters (exact matches only) and the
// eq-only labels internal callers send.
func (s sl1Selector) withMatchers(matchers []LabelMatcher, labels map[string]string) (sl1Selector, error) {
	for _, m := range matchers {
		switch strings.TrimSpace(m.Operator) {
		case "_eq", "=", "":
		default:
			return sl1Selector{}, fmt.Errorf("ScienceLogic SL1 filters on exact matches only (=); %s %s is not supported", m.Label, m.Operator)
		}
		if err := s.set(strings.TrimSpace(m.Label), strings.TrimSpace(m.Value)); err != nil {
			return sl1Selector{}, err
		}
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := s.set(strings.TrimSpace(k), strings.TrimSpace(labels[k])); err != nil {
			return sl1Selector{}, err
		}
	}
	return s, nil
}

// parseSL1Selector reads `<metric>{label="value", …}` with exact matchers only,
// where the metric is "sl1" or a native presentation name. A bare name parses with
// no labels: the Builder renders a picked metric that way before any filter.
// Whether a device was named is checked where one is needed.
func parseSL1Selector(q string) (sl1Selector, error) {
	q = strings.TrimSpace(q)
	open := strings.IndexByte(q, '{')
	if open < 0 {
		if q == "" || sl1PromQLCall.MatchString(q) || strings.ContainsAny(q, "[]") {
			return sl1Selector{}, errSL1NotSelector
		}
		return sl1Selector{Metric: q, Presentation: nativePresentation(q)}, nil
	}
	name := strings.TrimSpace(q[:open])
	if name == "" || !strings.HasSuffix(q, "}") || sl1PromQLCall.MatchString(name) {
		return sl1Selector{}, errSL1NotSelector
	}
	body := q[open+1 : len(q)-1]

	sel := sl1Selector{Metric: name, Presentation: nativePresentation(name)}
	seen := map[string]bool{}
	for i := 0; i < len(body); {
		for i < len(body) && (body[i] == ' ' || body[i] == ',' || body[i] == '\t' || body[i] == '\n') {
			i++
		}
		if i >= len(body) {
			break
		}
		start := i
		for i < len(body) && (body[i] == '_' || body[i] >= 'a' && body[i] <= 'z' || body[i] >= 'A' && body[i] <= 'Z' || body[i] >= '0' && body[i] <= '9') {
			i++
		}
		label := body[start:i]
		for i < len(body) && body[i] == ' ' {
			i++
		}
		if label != "" && i < len(body) && body[i] == '!' {
			return sl1Selector{}, fmt.Errorf("sl1 selector: only exact matches (label=\"value\") are supported")
		}
		if label == "" || i >= len(body) || body[i] != '=' {
			return sl1Selector{}, fmt.Errorf("sl1 selector: expected label=\"value\" near %q", sl1Excerpt(body[start:]))
		}
		i++
		if i < len(body) && (body[i] == '~' || body[i] == '=') {
			return sl1Selector{}, fmt.Errorf("sl1 selector: only exact matches (label=\"value\") are supported")
		}
		for i < len(body) && body[i] == ' ' {
			i++
		}
		if i >= len(body) || (body[i] != '"' && body[i] != '\'') {
			return sl1Selector{}, fmt.Errorf("sl1 selector: the value of %s must be in double or single quotes", label)
		}
		// The quoted token ends at the first quote not escaped; its escapes are Go's
		// (and PromQL's), so String's %q round-trips, tabs and newlines included.
		quote := body[i]
		start = i
		i++
		closed := false
		for i < len(body) {
			c := body[i]
			if c == '\\' && i+1 < len(body) {
				i += 2
				continue
			}
			i++
			if c == quote {
				closed = true
				break
			}
		}
		if !closed {
			return sl1Selector{}, fmt.Errorf("sl1 selector: unterminated value for %s", label)
		}
		token := body[start:i]
		if quote == '\'' {
			token = singleToDoubleQuoted(token)
		}
		value, err := strconv.Unquote(token)
		if err != nil {
			return sl1Selector{}, fmt.Errorf("sl1 selector: the value of %s has an invalid escape", label)
		}
		if seen[label] {
			return sl1Selector{}, fmt.Errorf("sl1 selector: %s is given twice", label)
		}
		seen[label] = true
		if err := sel.set(label, strings.TrimSpace(value)); err != nil {
			return sl1Selector{}, err
		}
	}
	return sel, nil
}

// singleToDoubleQuoted rewrites a PromQL single-quoted string as a double-quoted
// one with the same value, for strconv.Unquote: \' becomes ', a bare " is escaped.
func singleToDoubleQuoted(token string) string {
	inner := token[1 : len(token)-1]
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		switch {
		case c == '\\' && i+1 < len(inner) && inner[i+1] == '\'':
			b.WriteByte('\'')
			i++
		case c == '\\' && i+1 < len(inner):
			b.WriteByte(c)
			b.WriteByte(inner[i+1])
			i++
		case c == '"':
			b.WriteString(`\"`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// nativePresentation is the presentation a metric name stands for: itself, unless
// it is the sl1 form, which names the presentation as a label.
func nativePresentation(metric string) string {
	if metric == sl1MetricName {
		return ""
	}
	return metric
}

// requireDevice refuses a selector that names no device: one query reads one device.
func (s sl1Selector) requireDevice() error {
	if s.Device != "" {
		return nil
	}
	example := `CPU Overall Usage %{device="web-01"}`
	if s.native() {
		example = s.Metric + `{device="web-01"}`
	}
	return fmt.Errorf("sl1 selector: device is required, e.g. %s; one query reads one device", example)
}

func sl1Excerpt(s string) string {
	if len(s) > 30 {
		return s[:30] + "…"
	}
	return s
}

// sl1ProviderSource is what the provider needs from SL1; sl1client.Config
// satisfies it.
type sl1ProviderSource interface {
	sl1Source
	ListDevices(ctx context.Context, f sl1client.DeviceFilter) (sl1client.DevicePage, error)
	ClusterDevices(ctx context.Context, clusterID string) (sl1client.Cluster, error)
	Metrics(ctx context.Context, org string) ([]sl1client.MetricDef, error)
	Devices(ctx context.Context, q sl1client.DeviceQuery) ([]sl1client.ClusterDevice, bool, error)
}

// Seams for tests.
var (
	sl1AccountConfig = func(sc *security.RequestContext, accountID string) (sl1client.Config, integrations.SL1Scope, error) {
		return integrations.GetSL1ConfigForAccount(sc, accountID)
	}
	sl1NewProviderSource = func(cfg sl1client.Config) sl1ProviderSource { return cfg }
)

// sl1Session is one request's view of SL1: its config, what the account may see,
// and the breaker bookkeeping.
type sl1Session struct {
	cfg     sl1client.Config
	scope   integrations.SL1Scope
	src     sl1ProviderSource
	account string
	logger  interface {
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
	}
	// lookupOnly marks a session that only lists metrics or label values. Its
	// failures never open the breakers alert evidence shares: a slow drop-down is
	// not a reason to stop reading an alerting device.
	lookupOnly bool
	// authBreaksOnly: only SL1 refusing the credential opens a breaker from this
	// session. Set for the VM pages, whose many reads on a timer must not pause the
	// account's alert evidence and queries when one device is slow.
	authBreaksOnly bool
}

func openSL1Session(ctx *security.RequestContext, accountID string) (*sl1Session, error) {
	cfg, scope, err := sl1AccountConfig(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if sl1Breakers.isOpen(cfg.Key, accountID, sl1Now()) {
		return nil, sl1BreakerOpenError()
	}
	return &sl1Session{cfg: cfg, scope: scope, src: sl1NewProviderSource(cfg), account: accountID, logger: ctx.GetLogger()}, nil
}

// fail records a failed SL1 call for the breakers and returns it.
func (s *sl1Session) fail(err error) error {
	if s.lookupOnly || (s.authBreaksOnly && sl1BreakerScope(err) != sl1BreakIntegration) {
		return err
	}
	sl1Breakers.record(err, s.cfg.Key, s.account, sl1Now())
	return err
}

// failCredentials records only a refused credential, which fails every call the
// same way. Used for reads that only help resolve a query (the device hierarchy),
// whose slowness says nothing about whether the device's data can be read.
func (s *sl1Session) failCredentials(err error) error {
	if !s.lookupOnly && sl1BreakerScope(err) == sl1BreakIntegration {
		sl1Breakers.record(err, s.cfg.Key, s.account, sl1Now())
	}
	return err
}

// listDevices reads one page of devices and keeps only those the account may
// see. SL1's organization filter narrows the request; it is not trusted as the
// check: every device's own organization is compared here, exactly.
//
// It also returns how many devices SL1 sent on the page and matched in all, for
// paging.
func (s *sl1Session) listDevices(ctx context.Context, f sl1client.DeviceFilter) ([]sl1client.Device, int, int, error) {
	callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
	defer cancel()
	page, err := s.src.ListDevices(callCtx, f)
	if err != nil {
		return nil, 0, 0, s.fail(err)
	}
	visible := page.Devices[:0:0]
	for _, d := range page.Devices {
		if !s.scope.Allows(d.OrgID) {
			if f.Org != "" {
				// SL1 returned a device outside the organization it was asked for.
				s.logger.Warn("observability: SL1 organization filter returned a device of another organization; refused",
					"integration_id", s.cfg.Key, "asked_org", f.Org, "device_id", d.ID, "device_org", d.OrgID)
			}
			continue
		}
		visible = append(visible, d)
	}
	return visible, len(page.Devices), page.TotalMatched, nil
}

// orgs is the list of organizations to ask SL1 about: none (every one) for the
// service provider's account.
func (s *sl1Session) orgs() []string {
	if s.scope.All {
		return []string{""}
	}
	return s.scope.OrgIDs
}

type sl1DeviceCacheEntry struct {
	devices []sl1client.Device
	at      time.Time
}

var (
	sl1DeviceCacheMu sync.Mutex
	sl1DeviceCache   = map[string]sl1DeviceCacheEntry{}
)

// devicesNamed finds the visible devices with exactly this name. A lookup per
// organization is cached for a minute, keyed by integration, organization and
// name: it is the same answer for every account, and only reaches an account
// after its own organization check.
func (s *sl1Session) devicesNamed(ctx context.Context, name string) ([]sl1client.Device, error) {
	var out []sl1client.Device
	for _, org := range s.orgs() {
		devices, err := s.cachedDevices(ctx, name, sl1client.DeviceFilter{Org: org, Name: name, Limit: 20})
		if err != nil {
			return nil, err
		}
		for _, d := range devices {
			// Exact name, and the organization check again: a cached entry may have
			// been filled by another account's lookup of the same organization.
			if d.Name == name && s.scope.Allows(d.OrgID) {
				out = append(out, d)
			}
		}
	}
	return out, nil
}

// cachedDevices is one device lookup in one organization (f.Org), cached for a
// minute under the integration, the organization and lookup. Callers check every
// device's organization again.
func (s *sl1Session) cachedDevices(ctx context.Context, lookup string, f sl1client.DeviceFilter) ([]sl1client.Device, error) {
	now := sl1Now()
	key := s.cfg.Key + "|" + f.Org + "|" + lookup
	sl1DeviceCacheMu.Lock()
	e, ok := sl1DeviceCache[key]
	sl1DeviceCacheMu.Unlock()
	if ok && now.Sub(e.at) < sl1DeviceCacheTTL {
		return e.devices, nil
	}
	devices, _, _, err := s.listDevices(ctx, f)
	if err != nil {
		return nil, err
	}
	sl1DeviceCacheMu.Lock()
	sl1DeviceCache[key] = sl1DeviceCacheEntry{devices: devices, at: now}
	for k, old := range sl1DeviceCache {
		if now.Sub(old.at) >= sl1DeviceCacheTTL {
			delete(sl1DeviceCache, k)
		}
	}
	sl1DeviceCacheMu.Unlock()
	return devices, nil
}

// resolveDevice finds the one visible device the selector names: by name, and by
// parent_device, root_device and device_class when the name alone matches several
// devices or the selector gives them. A device the account may not see is reported
// exactly like one that does not exist, so a customer cannot learn what another
// customer's devices are called.
func (s *sl1Session) resolveDevice(ctx context.Context, sel sl1Selector) (sl1client.Device, error) {
	name := sel.Device
	narrowed := sel.Parent != "" || sel.Root != "" || sel.Class != ""
	var byName []sl1client.Device
	if !narrowed {
		devices, err := s.devicesNamed(ctx, name)
		if err != nil {
			return sl1client.Device{}, err
		}
		switch len(devices) {
		case 1:
			return devices[0], nil
		case 0:
			return sl1client.Device{}, s.noDeviceNamed(ctx, name)
		}
		byName = devices
	}

	// SL1's hierarchy (class, parent, root) is only readable through GraphQL.
	candidates, err := s.hierarchyNamed(ctx, name)
	if err != nil {
		if byName == nil {
			return sl1client.Device{}, err
		}
		ids := make([]string, 0, len(byName))
		for _, d := range byName {
			ids = append(ids, d.ID)
		}
		return sl1client.Device{}, fmt.Errorf("%d SL1 devices are named %q (ids %s), and SL1's device hierarchy could not be read to tell them apart: %v",
			len(byName), name, strings.Join(ids, ", "), err)
	}
	var matches []sl1client.ClusterDevice
	for _, d := range candidates {
		if (sel.Parent == "" || d.Parent == sel.Parent) && (sel.Root == "" || d.Root == sel.Root) && (sel.Class == "" || d.Kind == sel.Class) {
			matches = append(matches, d)
		}
	}
	switch len(matches) {
	case 1:
		d := matches[0]
		return sl1client.Device{ID: d.ID, Name: d.Name, OrgID: d.OrgID}, nil
	case 0:
		if len(candidates) == 0 {
			return sl1client.Device{}, s.noDeviceNamed(ctx, name)
		}
		return sl1client.Device{}, fmt.Errorf("no SL1 device named %q with %s in this account's SL1 organizations; devices named %q: %s",
			name, sl1Narrowing(sel), name, sl1DescribeDevices(candidates))
	default:
		if labels := sl1TellApart(matches); labels != "" {
			return sl1client.Device{}, fmt.Errorf("%d SL1 devices are named %q: %s; add %s to pick one",
				len(matches), name, sl1DescribeDevices(matches), labels)
		}
		return sl1client.Device{}, fmt.Errorf("%d SL1 devices are named %q: %s; SL1's labels do not tell them apart, so this one cannot be queried by name",
			len(matches), name, sl1DescribeDevices(matches))
	}
}

func (s *sl1Session) noDeviceNamed(ctx context.Context, name string) error {
	msg := fmt.Sprintf("no SL1 device named %q in this account's SL1 organizations", name)
	if similar := s.similarDevices(ctx, name); len(similar) > 0 {
		msg += "; similar names: " + strings.Join(similar, ", ")
	}
	return errors.New(msg)
}

// hierarchyNamed reads the visible devices with exactly this name, with their
// class, parent and root.
func (s *sl1Session) hierarchyNamed(ctx context.Context, name string) ([]sl1client.ClusterDevice, error) {
	var out []sl1client.ClusterDevice
	for _, org := range s.orgs() {
		callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
		devices, _, err := s.src.Devices(callCtx, sl1client.DeviceQuery{Org: org, Name: name})
		cancel()
		if err != nil {
			return nil, s.failCredentials(err)
		}
		for _, d := range devices {
			if d.Name == name && s.scope.Allows(d.OrgID) {
				out = append(out, d)
			}
		}
	}
	return out, nil
}

func sl1Narrowing(sel sl1Selector) string {
	var parts []string
	for _, kv := range [][2]string{{sl1LabelParent, sel.Parent}, {sl1LabelRoot, sel.Root}, {sl1LabelClass, sel.Class}} {
		if kv[1] != "" {
			parts = append(parts, fmt.Sprintf("%s=%q", kv[0], kv[1]))
		}
	}
	return strings.Join(parts, ", ")
}

func sl1DescribeDevices(devices []sl1client.ClusterDevice) string {
	parts := make([]string, 0, len(devices))
	for _, d := range devices {
		parts = append(parts, fmt.Sprintf("id %s (%s=%q, %s=%q, %s=%q)", d.ID, sl1LabelClass, d.Kind, sl1LabelParent, d.Parent, sl1LabelRoot, d.Root))
	}
	return strings.Join(parts, "; ")
}

// sl1TellApart names the labels whose values differ among the devices, the ones
// that can pick one of them.
func sl1TellApart(devices []sl1client.ClusterDevice) string {
	differ := func(get func(sl1client.ClusterDevice) string) bool {
		for _, d := range devices[1:] {
			if get(d) != get(devices[0]) {
				return true
			}
		}
		return false
	}
	var labels []string
	if differ(func(d sl1client.ClusterDevice) string { return d.Parent }) {
		labels = append(labels, sl1LabelParent)
	}
	if differ(func(d sl1client.ClusterDevice) string { return d.Root }) {
		labels = append(labels, sl1LabelRoot)
	}
	if differ(func(d sl1client.ClusterDevice) string { return d.Kind }) {
		labels = append(labels, sl1LabelClass)
	}
	return strings.Join(labels, " or ")
}

// similarDevices offers a few visible names containing the asked name, so a
// near miss ("web-01" for "web-01.example.com") is one step from an answer.
func (s *sl1Session) similarDevices(ctx context.Context, name string) []string {
	seen := map[string]bool{}
	var out []string
	for _, org := range s.orgs() {
		devices, _, _, err := s.listDevices(ctx, sl1client.DeviceFilter{Org: org, NameContains: name, Limit: sl1MaxSuggestions})
		if err != nil {
			return out
		}
		for _, d := range devices {
			if !seen[d.Name] {
				seen[d.Name] = true
				out = append(out, d.Name)
			}
			if len(out) == sl1MaxSuggestions {
				return out
			}
		}
	}
	return out
}

// presentations reads the device's metrics that SL1 has data for and still
// collects.
func (s *sl1Session) presentations(ctx context.Context, deviceID string) ([]sl1client.Presentation, error) {
	callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
	defer cancel()
	index, err := s.src.PerformanceIndex(callCtx, deviceID)
	if err != nil {
		return nil, s.fail(err)
	}
	out := index[:0:0]
	for _, p := range index {
		if p.DataFound && p.CollectionEnabled {
			out = append(out, p)
		}
	}
	return out, nil
}

// pickPresentation matches a selector against what the device has. A miss names
// what is there, so the next query can be right.
func pickPresentation(sel sl1Selector, device sl1client.Device, index []sl1client.Presentation) (sl1client.Presentation, error) {
	if sel.Presentation == "" {
		return sl1client.Presentation{}, fmt.Errorf(`sl1 selector: presentation is required; list them with label "presentation" for device %q`, device.Name)
	}
	var matches []sl1client.Presentation
	for _, p := range index {
		if p.Name == sel.Presentation && (sel.App == "" || p.App == sel.App) {
			matches = append(matches, p)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		names := make([]string, 0, len(index))
		for _, p := range index {
			if sel.App == "" || p.App == sel.App {
				names = append(names, p.Name)
			}
		}
		sort.Strings(names)
		if len(names) > 20 {
			names = append(names[:20], "…")
		}
		where := ""
		if sel.App != "" {
			where = " in " + sel.App
		}
		return sl1client.Presentation{}, fmt.Errorf("device %q has no presentation %q%s with data; it has: %s",
			device.Name, sel.Presentation, where, strings.Join(names, "; "))
	default:
		apps := make([]string, 0, len(matches))
		for _, p := range matches {
			apps = append(apps, p.App)
		}
		return sl1client.Presentation{}, fmt.Errorf("presentation %q is in several apps on %q (%s); add app=\"…\"",
			sel.Presentation, device.Name, strings.Join(apps, "; "))
	}
}

// sl1MetricFor returns the catalog entry with its verified unit, or an entry that
// keeps SL1's number and says so. An uncatalogued metric with many indexes is
// reduced to avg and max rather than summed: a sum is only right for throughput.
func sl1MetricFor(p sl1client.Presentation) sl1Metric {
	for _, m := range sl1PresentationCatalog {
		if m.App == p.App && m.Pres == p.Name {
			return m
		}
	}
	return sl1Metric{App: p.App, Pres: p.Name, Unit: sl1UnitAsReported, Scale: 1, Percent: true}
}

// FetchMetricsQuery answers up to four selectors. A selector that fails carries
// its error on its own result; only an account SL1 is not available to fails the
// request.
func (s *SL1MetricSource) FetchMetricsQuery(ctx *security.RequestContext, req FetchMetricsRequest) (OutputMetricQuery, error) {
	if len(req.Queries) > sl1MaxQueryKeys {
		return OutputMetricQuery{}, fmt.Errorf("ScienceLogic SL1 answers at most %d selectors per request; got %d", sl1MaxQueryKeys, len(req.Queries))
	}
	session, err := openSL1Session(ctx, req.AccountId)
	if err != nil {
		return OutputMetricQuery{}, err
	}

	begin, end := orionWindow(req.StartTime, req.EndTime)
	clipped := false
	if end.Sub(begin) > sl1MaxRawWindow {
		begin, clipped = end.Add(-sl1MaxRawWindow), true
	}

	results := make([]QueryResult, 0, len(req.Queries))
	for _, key := range sortedKeys(req.Queries) {
		result := QueryResult{QueryKey: key, Query: req.Queries[key], Payload: []Result{}}
		payload, note, qErr := session.query(ctx.GetContext(), req.Queries[key], req.LabelMatchers, req.Labels, begin, end, req.Instant)
		if qErr != nil {
			msg := qErr.Error()
			result.Error = &msg
		} else {
			result.Payload = payload
			result.Note = note
			if clipped {
				result.Note += "; SL1 keeps about 24 h of raw samples, so the window was cut to the last 24 h"
			}
		}
		results = append(results, result)
	}
	return OutputMetricQuery{Results: results}, nil
}

func (s *sl1Session) query(ctx context.Context, q string, matchers []LabelMatcher, labels map[string]string, begin, end time.Time, instant bool) ([]Result, string, error) {
	sel, err := parseSL1Selector(q)
	if err != nil {
		return nil, "", err
	}
	if sel, err = sel.withMatchers(matchers, labels); err != nil {
		return nil, "", err
	}
	if err := sel.requireDevice(); err != nil {
		return nil, "", err
	}
	device, err := s.resolveDevice(ctx, sel)
	if err != nil {
		return nil, "", err
	}
	index, err := s.presentations(ctx, device.ID)
	if err != nil {
		return nil, "", err
	}
	p, err := pickPresentation(sel, device, index)
	if err != nil {
		return nil, "", err
	}
	callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
	defer cancel()
	series, err := s.src.PresentationData(callCtx, device.ID, p.ID, begin, end)
	if err != nil {
		return nil, "", s.fail(err)
	}
	m := sl1MetricFor(p)
	if m.Unit == sl1UnitAsReported {
		if u := s.cachedUnit(p.App, p.Name); u != "" {
			m.Unit = u
		}
	}
	payload := reduceSL1Series(series, m, device.ID, device.Name)
	if instant {
		for i := range payload {
			n := len(payload[i].Values)
			if n > 0 {
				payload[i].Timestamps = payload[i].Timestamps[n-1:]
				payload[i].Values = payload[i].Values[n-1:]
			}
		}
	}
	note := fmt.Sprintf("unit: %s; %s / %s on device %s (id %s); SL1 polls about every 5 minutes", m.Unit, p.App, p.Name, device.Name, device.ID)
	if len(payload) == 0 {
		note = fmt.Sprintf("SL1 has no samples for %s / %s on device %s in this window", p.App, p.Name, device.Name)
	}
	return payload, note, nil
}

// GetQuery returns the selector, normalised, after checking it parses. The
// Builder sends the picked metric as the query and its filters as label
// matchers; they become the selector's labels.
func (s *SL1MetricSource) GetQuery(_ *security.RequestContext, req FetchMetricsRequest) (string, error) {
	keys := sortedKeys(req.Queries)
	if len(keys) == 0 {
		return "", nil
	}
	sel, err := parseSL1Selector(req.Queries[keys[0]])
	if err != nil {
		return "", err
	}
	if sel, err = sel.withMatchers(req.LabelMatchers, req.Labels); err != nil {
		return "", err
	}
	return sel.String(), nil
}

// WrapAggregate implements MetricAggregateWrapper: the selector has no functions,
// so an aggregate is refused rather than wrapped in PromQL SL1 cannot run.
func (s *SL1MetricSource) WrapAggregate(expr string, aggregateOperator string) (string, error) {
	if aggregateOperator == "" {
		return expr, nil
	}
	return "", fmt.Errorf("aggregate_operator %q is not supported for ScienceLogic SL1: its selectors have no functions; SL1 itself reduces a metric with many indexes to avg and max", aggregateOperator)
}

// FetchMetricList lists SL1's own metric names (presentation names) for the
// account's organizations, from SL1's metric list, plus the sl1 form that names
// the presentation as a label.
func (s *SL1MetricSource) FetchMetricList(ctx *security.RequestContext, req FetchMetricsListRequest) ([]OutputMetrics, error) {
	cfg, scope, err := sl1AccountConfig(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	session := &sl1Session{cfg: cfg, scope: scope, src: sl1NewProviderSource(cfg), account: req.AccountId, logger: ctx.GetLogger(), lookupOnly: true}
	return session.metricList(ctx.GetContext()), nil
}

// LabelValuesApplyLabelMatchers marks SL1MetricSource as applying
// request.label_matchers in FetchMetricLabelValues (ScopedMetricLabelValuesSource).
func (s *SL1MetricSource) LabelValuesApplyLabelMatchers() {}

// sl1LabelMatchers reads request.label_matchers. SL1 filters on exact matches of
// its own labels only; anything else is refused rather than ignored, because an
// ignored filter returns the unfiltered values as if they were the answer.
func sl1LabelMatchers(req FetchMetricsLabelValueRequest) ([]LabelMatcher, error) {
	raw, _ := req.Request["label_matchers"].([]any)
	out := make([]LabelMatcher, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("label_matchers must be a list of {label, operator, value}")
		}
		label, _ := m["label"].(string)
		value, _ := m["value"].(string)
		operator, _ := m["operator"].(string)
		label, value, operator = strings.TrimSpace(label), strings.TrimSpace(value), strings.TrimSpace(operator)
		if label == "" || value == "" {
			continue
		}
		switch operator {
		case "_eq", "=", "":
		default:
			return nil, fmt.Errorf("ScienceLogic SL1 filters on exact matches only (=); %s %s is not supported", label, operator)
		}
		switch label {
		case sl1LabelDevice, sl1LabelApp, sl1LabelPresentation, sl1LabelParent, sl1LabelRoot, sl1LabelClass:
		default:
			return nil, fmt.Errorf("ScienceLogic SL1 has labels device, app, presentation, parent_device, root_device and device_class; %q is not one", label)
		}
		out = append(out, LabelMatcher{Label: label, Operator: "_eq", Value: value})
	}
	return out, nil
}

// withoutLabel drops the matchers on one label: a filter on the label being
// listed would only ever list itself.
func withoutLabel(matchers []LabelMatcher, label string) []LabelMatcher {
	out := make([]LabelMatcher, 0, len(matchers))
	for _, m := range matchers {
		if m.Label != label {
			out = append(out, m)
		}
	}
	return out
}

// sl1IsLegacyMetric reports whether a metric (as the label calls receive it) is
// the sl1 form: "sl1", an sl1{…} selector, or nothing.
func sl1IsLegacyMetric(metric string) bool {
	metric = strings.TrimSpace(metric)
	return metric == "" || metric == sl1MetricName || strings.HasPrefix(metric, sl1MetricName+"{")
}

// FetchMetricsLabels lists the selector's labels: device and the labels that tell
// devices apart for a native metric; device, app and presentation for the sl1 form.
func (s *SL1MetricSource) FetchMetricsLabels(_ *security.RequestContext, req FetchMetricLabelsRequest) ([]OutputMetricLabels, error) {
	if sl1IsLegacyMetric(req.MetricName) {
		return []OutputMetricLabels{{Label: sl1LabelDevice}, {Label: sl1LabelApp}, {Label: sl1LabelPresentation}}, nil
	}
	return []OutputMetricLabels{{Label: sl1LabelDevice}, {Label: sl1LabelApp}, {Label: sl1LabelParent}, {Label: sl1LabelRoot}, {Label: sl1LabelClass}}, nil
}

// FetchMetricLabelValues answers a label for the Builder or for Nubi.
//
// For a native metric (request.metric_name "CPU Overall Usage %"), device,
// parent_device, root_device and device_class list the visible devices that
// collect it, narrowed by request.label_matchers; app lists the Dynamic
// Applications carrying that presentation (on one device when a device matcher is
// given).
//
// For the sl1 form, device lists the visible devices (filtered on the SL1 side by
// request.filter, at most 500), and app and presentation list one device's
// (request.metric_name naming the device, as sl1{device="…"} or by name, or the
// device given in request.label_matchers).
//
// Every path applies request.label_matchers (exact matches; anything else is
// refused). None of these reads opens a breaker.
func (s *SL1MetricSource) FetchMetricLabelValues(ctx *security.RequestContext, req FetchMetricsLabelValueRequest) ([]OutputMetricsLabelValues, error) {
	matchers, err := sl1LabelMatchers(req)
	if err != nil {
		return nil, err
	}
	matchers = withoutLabel(matchers, req.Label)
	session, err := openSL1Session(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}
	session.lookupOnly = true
	target := requestedMetricName(req)
	if target == "" {
		target = strings.TrimSpace(orionRequestString(req.Request, "metric"))
	}
	filter := strings.TrimSpace(orionRequestString(req.Request, "filter"))

	switch req.Label {
	case sl1LabelParent, sl1LabelRoot, sl1LabelClass:
		return session.nativeLabelValues(ctx.GetContext(), req.Label, target, matchers, filter)
	case sl1LabelDevice:
		if !sl1IsLegacyMetric(target) || len(matchers) > 0 {
			return session.nativeLabelValues(ctx.GetContext(), req.Label, target, matchers, filter)
		}
		return session.deviceValues(ctx.GetContext(), filter)
	case sl1LabelApp, sl1LabelPresentation:
		// A bare name is a native metric when SL1 collects one by that name, and
		// otherwise the device the sl1 form's lookups name.
		if req.Label == sl1LabelApp && !sl1IsLegacyMetric(target) && session.isNativeMetric(ctx.GetContext(), target) {
			return session.nativeLabelValues(ctx.GetContext(), req.Label, target, matchers, filter)
		}
		sel := sl1Selector{Metric: sl1MetricName, Device: target}
		if strings.HasPrefix(target, sl1MetricName+"{") || target == sl1MetricName {
			parsed, perr := parseSL1Selector(target)
			if perr != nil {
				return nil, perr
			}
			sel = parsed
		}
		if sel, err = sel.withMatchers(matchers, nil); err != nil {
			return nil, err
		}
		if sel.Device == "" {
			return nil, fmt.Errorf(`name the device, in metric (sl1{device="web-01"}) or as a device filter, to list its %ss`, req.Label)
		}
		device, err := session.resolveDevice(ctx.GetContext(), sel)
		if err != nil {
			return nil, err
		}
		index, err := session.presentations(ctx.GetContext(), device.ID)
		if err != nil {
			return nil, err
		}
		return sl1IndexValues(index, req.Label, sel), nil
	}
	return nil, fmt.Errorf("ScienceLogic SL1 has labels device, app, presentation, parent_device, root_device and device_class; %q is not one", req.Label)
}

func (s *sl1Session) deviceValues(ctx context.Context, filter string) ([]OutputMetricsLabelValues, error) {
	var out []OutputMetricsLabelValues
	seen := map[string]bool{}
	more := false
	for _, org := range s.orgs() {
		for offset := 0; ; {
			if len(out) >= sl1client.MaxDeviceLimit {
				more = true
				break
			}
			devices, sent, total, err := s.listDevices(ctx, sl1client.DeviceFilter{Org: org, NameContains: filter,
				Limit: sl1client.MaxDeviceLimit - len(out), Offset: offset})
			if err != nil {
				return nil, err
			}
			for _, d := range devices {
				if !seen[d.Name] && len(out) < sl1client.MaxDeviceLimit {
					seen[d.Name] = true
					out = append(out, OutputMetricsLabelValues{Value: d.Name, Attributes: map[string]any{"sl1_device_id": d.ID, "ip": d.IP}})
				}
			}
			offset += sent
			if sent == 0 || offset >= total {
				break
			}
		}
		if more {
			break
		}
	}
	if more && len(out) > 0 {
		out[len(out)-1].Attributes["truncated"] = fmt.Sprintf("more than %d devices; narrow with filter", sl1client.MaxDeviceLimit)
	}
	return out, nil
}

// sl1IndexValues lists a device's apps (only those carrying sel.Presentation when
// one is given) or its presentations (only sel.App's when one is given).
func sl1IndexValues(index []sl1client.Presentation, label string, sel sl1Selector) []OutputMetricsLabelValues {
	app := sel.App
	seen := map[string]bool{}
	var out []OutputMetricsLabelValues
	for _, p := range index {
		if label == sl1LabelApp {
			if sel.Presentation != "" && p.Name != sel.Presentation {
				continue
			}
			if !seen[p.App] {
				seen[p.App] = true
				out = append(out, OutputMetricsLabelValues{Value: p.App})
			}
			continue
		}
		if app != "" && p.App != app {
			continue
		}
		key := p.App + "\x00" + p.Name
		if !seen[key] {
			seen[key] = true
			out = append(out, OutputMetricsLabelValues{Value: p.Name, Attributes: map[string]any{"app": p.App, "unit": sl1MetricFor(p).Unit}})
		}
	}
	return out
}

// GetSupportedOperators is exact match only: a selector names one device.
func (s *SL1MetricSource) GetSupportedOperators() []string {
	return []string{"_eq"}
}
