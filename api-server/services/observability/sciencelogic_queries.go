package observability

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"
)

// ScienceLogic SL1 answers the Kubernetes utilisation keys from the devices its
// Kubernetes PowerPack creates: a cluster, its nodes and its controllers
// (Deployment, Daemon Set, Stateful Set, Job). There are no pod or container
// devices, and namespace devices carry no performance data, so pod and namespace
// requests get a note.
//
// The account's cluster is set explicitly (cluster_device_id in the SL1
// integration's organization access list). Its devices are read in one GraphQL
// call, and every device, the cluster's own included, must belong to an
// organization the account may read.
//
// Units come from sl1PresentationCatalog. Each presentation read here has one
// collection index on SL1 12.3.14, because the PowerPack totals per controller,
// node and cluster; more than one is reported rather than guessed at. See
// docs/sciencelogic-integration-spec.md for how the units were derived.

// sl1UtilSource is the SL1 presentation one key reads at one scope.
type sl1UtilSource struct {
	App  string
	Pres string
}

const (
	sl1K8sController     = "Kubernetes: Controller Performance"
	sl1K8sControllerPods = "Kubernetes: Controller Pod Performance"
	sl1K8sNode           = "Kubernetes: Node Performance"
	sl1K8sCluster        = "Kubernetes: Cluster Performance"

	sl1NodeCPU    = "CPU Cores"
	sl1NodeMemory = "Memory Bytes"
)

// sl1WorkloadKeys are read from the controller's device.
var sl1WorkloadKeys = map[UtilisationKey]sl1UtilSource{
	KeyCPUUsage:       {sl1K8sControllerPods, "CPU"},
	KeyMemoryUsage:    {sl1K8sControllerPods, "Memory"},
	KeyCPURequest:     {sl1K8sController, "Total CPU Resource Request"},
	KeyCPULimit:       {sl1K8sController, "Total CPU Resource Limit"},
	KeyMemoryRequest:  {sl1K8sController, "Total Memory Request"},
	KeyMemoryLimit:    {sl1K8sController, "Total Memory Limit"},
	KeyReplicaDefined: {sl1K8sController, "Number of Replicas Status"},
	KeyReplicaReady:   {sl1K8sController, "Ready Replicas Status"},
}

const (
	sl1NodeCPUPct    = "CPU Utilization"
	sl1NodeMemoryPct = "Memory Utilization"
)

// sl1NodeCapacityKeys are a node's size, which SL1 does not report: estimated from
// its usage and the utilisation SL1 computes against that size. Prometheus answers
// these keys at node scope from allocatable; SL1's estimate is capacity.
var sl1NodeCapacityKeys = map[UtilisationKey][2]string{
	KeyCPUTotal: {sl1NodeCPU, sl1NodeCPUPct},
	KeyMemTotal: {sl1NodeMemory, sl1NodeMemoryPct},
}

// sl1NodeMemorySize is a node's memory size, read when SL1 also monitors the node
// as a Linux host: Physical Memory Size is KiB (32314204 on the trial's node is its
// 33089.744896 MB cluster Total Memory Capacity exactly). A node without it falls
// back to the estimate.
var sl1NodeMemorySize = sl1UtilSource{"Linux: Memory Performance", "Physical Memory Size"}

const (
	sl1MeasuredMemoryNote = "memory size is SL1's Linux: Memory Performance / Physical Memory Size; this is the node's capacity, not allocatable"
	sl1CapacityNote       = "estimated as usage ÷ utilisation; this is the node's capacity, SL1 reports no allocatable"
	sl1TooIdleNote        = "node too idle to estimate capacity"
	// sl1MinCapacityPct skips polls whose utilisation is too small to divide by.
	sl1MinCapacityPct = 5.0
)

// sl1NodeKeys are read from the matched nodes: the _line and percent keys one
// series per node, the others summed across them.
var sl1NodeKeys = map[UtilisationKey]sl1UtilSource{
	KeyCPUUsage:           {sl1K8sNode, sl1NodeCPU},
	KeyMemoryUsage:        {sl1K8sNode, sl1NodeMemory},
	KeyCPUUsageLine:       {sl1K8sNode, sl1NodeCPU},
	KeyMemoryUsageLine:    {sl1K8sNode, sl1NodeMemory},
	KeyCPUUsagePercent:    {sl1K8sNode, sl1NodeCPUPct},
	KeyMemoryUsagePercent: {sl1K8sNode, sl1NodeMemoryPct},
}

// sl1ClusterKeys are read from the cluster's own device. SL1 has no cluster-wide
// limit, so cpu_limit and memory_limit get a note.
var sl1ClusterKeys = map[UtilisationKey]sl1UtilSource{
	KeyCPUTotal:      {sl1K8sCluster, "Total CPU Capacity"},
	KeyMemTotal:      {sl1K8sCluster, "Total Memory Capacity"},
	KeyCPURequest:    {sl1K8sCluster, "Total CPU Requests"},
	KeyMemoryRequest: {sl1K8sCluster, "Total Memory Requests"},
}

// sl1ClusterNodeSum is a cluster key computed from every node's usage, summed per
// poll. With Over set it is reduced over the window to one point, as Prometheus's
// quantile_over_time / max_over_time over the cluster sum.
type sl1ClusterNodeSum struct {
	Pres string
	Over ParsedAggregate
}

var sl1ClusterNodeKeys = map[UtilisationKey]sl1ClusterNodeSum{
	KeyCPUReal:       {Pres: sl1NodeCPU},
	KeyCPUUsageTrend: {Pres: sl1NodeCPU},
	KeyP50CPU:        {Pres: sl1NodeCPU, Over: ParsedAggregate{Name: "quantile", Quantile: 0.5}},
	KeyP90CPU:        {Pres: sl1NodeCPU, Over: ParsedAggregate{Name: "quantile", Quantile: 0.9}},
	KeyMaxUsageCPU:   {Pres: sl1NodeCPU, Over: ParsedAggregate{Name: AggregateMax}},
	KeyMemReal:       {Pres: sl1NodeMemory},
	KeyMemUsageTrend: {Pres: sl1NodeMemory},
	KeyP50Mem:        {Pres: sl1NodeMemory, Over: ParsedAggregate{Name: "quantile", Quantile: 0.5}},
	KeyP90Mem:        {Pres: sl1NodeMemory, Over: ParsedAggregate{Name: "quantile", Quantile: 0.9}},
	KeyMaxUsageMem:   {Pres: sl1NodeMemory, Over: ParsedAggregate{Name: AggregateMax}},
}

// sl1UtilisationRefusals say why a key SL1 cannot answer has no data. Other
// unanswered keys get completeUtilisationResults' generic note.
var sl1UtilisationRefusals = map[UtilisationKey]string{
	KeyPodCount:          "ScienceLogic SL1's pod count includes pods that have ended, so it is not shown",
	KeyCPUUsageByPod:     sl1NoPods,
	KeyMemoryUsageByPod:  sl1NoPods,
	KeyCPUUsageMaxPod:    sl1NoPods,
	KeyMemoryUsageMaxPod: sl1NoPods,
}

const sl1NoPods = "ScienceLogic SL1 has no pod or container devices"

// sl1ControllerKinds maps a request's kind to the SL1 device kinds it may be.
var sl1ControllerKinds = map[string][]string{
	"deployment":  {"Deployment"},
	"statefulset": {"Stateful Set"},
	"daemonset":   {"Daemon Set"},
	"job":         {"Job"},
	"workload":    {"Deployment", "Stateful Set", "Daemon Set", "Job"},
}

const (
	// sl1MaxUtilNodes bounds one node request: every node costs SL1 calls through
	// the integration's shared request slots.
	sl1MaxUtilNodes    = 50
	sl1ClusterCacheTTL = time.Minute
	sl1IndexCacheTTL   = 10 * time.Minute
)

// sl1UtilScope is what a request is about.
type sl1UtilScope int

const (
	sl1ScopeWorkload sl1UtilScope = iota
	sl1ScopeNode
	sl1ScopeCluster
	sl1ScopeVM
	sl1ScopeVMFleet
)

// sl1RequestScope reads the scope from the request, or why SL1 has nothing for it.
func sl1RequestScope(meta RequestMetadata) (sl1UtilScope, string) {
	kind := strings.ToLower(strings.TrimSpace(meta.Kind))
	switch {
	case kind == "vm":
		return sl1ScopeVM, ""
	case kind == "vm_fleet":
		return sl1ScopeVMFleet, ""
	case kind == "node" || (kind == "" && meta.NodeName != ""):
		// With no node named, only active_nodes is answered (see nodes).
		if strings.TrimSpace(meta.NodeName) == "" && !slices.Contains(meta.RequestedMetrics, string(KeyActiveNodes)) {
			return 0, sl1NoNodeNamed
		}
		return sl1ScopeNode, ""
	case kind == "pod":
		return 0, sl1NoPods
	case kind == "pvc":
		return 0, "ScienceLogic SL1 has no volume devices"
	case kind == "namespace":
		return 0, "ScienceLogic SL1 reports no namespace totals"
	case meta.Name != "":
		if kind == "" {
			kind = "workload"
		}
		if _, ok := sl1ControllerKinds[kind]; !ok {
			return 0, fmt.Sprintf("ScienceLogic SL1 has no %s devices", kind)
		}
		return sl1ScopeWorkload, ""
	case meta.Namespace != "":
		return 0, "ScienceLogic SL1 reports no namespace totals"
	}
	return sl1ScopeCluster, ""
}

// fetchSL1Utilisation answers the utilisation keys SL1 can for one request. A
// key SL1 has no source for is left out, and completeUtilisationResults notes it.
func fetchSL1Utilisation(ctx *security.RequestContext, req GetUtilisationTrendRequest, meta RequestMetadata, instant bool) OutputMetricQuery {
	keys := meta.RequestedMetrics
	scope, reason := sl1RequestScope(meta)
	if reason != "" {
		return sl1UtilisationNotes(keys, reason)
	}
	session, err := openSL1Session(ctx, req.AccountId)
	if err != nil {
		if errors.Is(err, integrations.ErrSL1NotLinked) || errors.Is(err, integrations.ErrSL1NoOrganizations) {
			return sl1UtilisationNotes(keys, err.Error())
		}
		return sl1UtilisationErrors(keys, err.Error())
	}
	// A VM account has no cluster: its pages are answered before the cluster is read.
	if scope == sl1ScopeVM || scope == sl1ScopeVMFleet {
		return fetchSL1VMUtilisation(ctx, session, req, meta, scope, instant)
	}
	if session.scope.ClusterDeviceID == "" {
		return sl1UtilisationNotes(keys, "No ScienceLogic SL1 Kubernetes cluster is set for this account: add cluster_device_id to its entry in the SL1 integration's Organization access")
	}
	c := ctx.GetContext()
	cluster, note, err := session.k8sCluster(c)
	if err != nil {
		return sl1UtilisationErrors(keys, err.Error())
	}
	if note != "" {
		return sl1UtilisationNotes(keys, note)
	}

	begin, end := orionWindow(req.StartTime, req.EndTime)
	clipNote := ""
	if end.Sub(begin) > sl1MaxRawWindow {
		begin, clipNote = end.Add(-sl1MaxRawWindow), "SL1 keeps about 24 h of raw samples, so the window was cut to the last 24 h"
	}
	// An aggregate collapses a fetched range below, as for Orion.
	if meta.Aggregate.Name != "" {
		instant = false
	}
	f := &sl1UtilFetch{session: session, begin: begin, end: end}

	var results []QueryResult
	switch scope {
	case sl1ScopeWorkload:
		results = f.workload(c, cluster, meta, keys)
	case sl1ScopeNode:
		results = f.nodes(c, cluster, meta.NodeName, keys)
	case sl1ScopeCluster:
		results = f.cluster(c, cluster, keys)
	}
	for i := range results {
		if results[i].Error != nil || len(results[i].Payload) == 0 {
			continue
		}
		if instant && !sl1Windowed(results[i].QueryKey) {
			for j := range results[i].Payload {
				lastSampleOnly(&results[i].Payload[j])
			}
		}
		sl1AddNote(&results[i], clipNote)
	}
	orionCollapseOverTime(results, meta)
	for _, k := range keys {
		if note, ok := sl1UtilisationRefusals[UtilisationKey(k)]; ok && !sl1HasResult(results, k) {
			results = append(results, QueryResult{QueryKey: k, Payload: []Result{}, Note: note})
		}
	}
	return OutputMetricQuery{Results: results}
}

// sl1Windowed reports whether a key already describes the whole window.
func sl1Windowed(key string) bool {
	s, ok := sl1ClusterNodeKeys[UtilisationKey(key)]
	return ok && s.Over.Name != ""
}

func lastSampleOnly(r *Result) {
	if n := len(r.Values); n > 0 {
		r.Timestamps, r.Values = r.Timestamps[n-1:], r.Values[n-1:]
	}
}

func sl1HasResult(results []QueryResult, key string) bool {
	for _, r := range results {
		if r.QueryKey == key {
			return true
		}
	}
	return false
}

// sl1AddNote appends a note to a result's own, unless the result failed.
func sl1AddNote(r *QueryResult, note string) {
	if note == "" || r.Error != nil {
		return
	}
	r.Note = strings.TrimPrefix(r.Note+"; "+note, "; ")
}

// sl1TruncatedNote says the cluster read stopped at the client's cap, so a device
// past it was not seen and a sum over nodes may be partial.
func sl1TruncatedNote(cluster sl1client.Cluster) string {
	if !cluster.Truncated {
		return ""
	}
	return fmt.Sprintf("ScienceLogic SL1 lists more than %d devices under cluster %s; only the first %d were read",
		sl1client.MaxClusterDevices, cluster.Root.Name, sl1client.MaxClusterDevices)
}

func sl1UtilisationNotes(keys []string, note string) OutputMetricQuery {
	out := make([]QueryResult, 0, len(keys))
	for _, k := range keys {
		out = append(out, QueryResult{QueryKey: k, Payload: []Result{}, Note: note})
	}
	return OutputMetricQuery{Results: out}
}

func sl1UtilisationErrors(keys []string, msg string) OutputMetricQuery {
	out := make([]QueryResult, 0, len(keys))
	for _, k := range keys {
		m := msg
		out = append(out, QueryResult{QueryKey: k, Payload: []Result{}, Error: &m, Note: "Query failed: " + msg})
	}
	return OutputMetricQuery{Results: out}
}

type sl1ClusterCacheEntry struct {
	cluster sl1client.Cluster
	at      time.Time
}

var (
	sl1ClusterCacheMu sync.Mutex
	sl1ClusterCache   = map[string]sl1ClusterCacheEntry{}
)

// k8sCluster reads the account's cluster and keeps the devices the account may
// see. The read is cached for a minute per integration and cluster: it is the
// same answer for every account, and reaches one only after its own organization
// check here. A note means the cluster cannot be used, and says why.
func (s *sl1Session) k8sCluster(ctx context.Context) (sl1client.Cluster, string, error) {
	key := s.cfg.Key + "|" + s.scope.ClusterDeviceID
	sl1ClusterCacheMu.Lock()
	entry, ok := sl1ClusterCache[key]
	sl1ClusterCacheMu.Unlock()
	if !ok || sl1Now().Sub(entry.at) >= sl1ClusterCacheTTL {
		callCtx, cancel := context.WithTimeout(ctx, 3*sl1PerCallTimeout)
		defer cancel()
		cluster, err := s.src.ClusterDevices(callCtx, s.scope.ClusterDeviceID)
		if err != nil {
			return sl1client.Cluster{}, "", s.fail(err)
		}
		entry = sl1ClusterCacheEntry{cluster: cluster, at: sl1Now()}
		sl1ClusterCacheMu.Lock()
		sl1ClusterCache[key] = entry
		sl1ClusterCacheMu.Unlock()
	}

	root := entry.cluster.Root
	if !s.scope.Allows(root.OrgID) {
		return sl1client.Cluster{}, fmt.Sprintf("ScienceLogic SL1 device %s is not in an organization this account may read", s.scope.ClusterDeviceID), nil
	}
	if !strings.EqualFold(root.Class, "Kubernetes") || root.Kind != "Cluster" {
		return sl1client.Cluster{}, fmt.Sprintf("ScienceLogic SL1 device %s (%s) is not a Kubernetes cluster", s.scope.ClusterDeviceID, root.Name), nil
	}
	out := sl1client.Cluster{Root: root, Truncated: entry.cluster.Truncated}
	for _, d := range entry.cluster.Devices {
		if s.scope.Allows(d.OrgID) {
			out.Devices = append(out.Devices, d)
		}
	}
	return out, "", nil
}

type sl1IndexCacheEntry struct {
	index []sl1client.Presentation
	at    time.Time
}

var (
	sl1IndexCacheMu sync.Mutex
	sl1IndexCache   = map[string]sl1IndexCacheEntry{}
)

// cachedPresentations is presentations, kept for ten minutes per integration and
// device: a device's presentation ids do not change, and a node list would
// otherwise read every node's index on every load. Callers have already checked
// the device's organization.
func (s *sl1Session) cachedPresentations(ctx context.Context, deviceID string) ([]sl1client.Presentation, error) {
	key := s.cfg.Key + "|" + deviceID
	sl1IndexCacheMu.Lock()
	entry, ok := sl1IndexCache[key]
	sl1IndexCacheMu.Unlock()
	if ok && sl1Now().Sub(entry.at) < sl1IndexCacheTTL {
		return entry.index, nil
	}
	index, err := s.presentations(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	sl1IndexCacheMu.Lock()
	sl1IndexCache[key] = sl1IndexCacheEntry{index: index, at: sl1Now()}
	sl1IndexCacheMu.Unlock()
	return index, nil
}

// sl1UtilFetch reads presentations for one utilisation request.
type sl1UtilFetch struct {
	session    *sl1Session
	begin, end time.Time

	// indexes holds each device's presentation index for this request, read once
	// per device before its keys are fetched in parallel.
	indexMu sync.Mutex
	indexes map[string]sl1IndexResult
}

type sl1IndexResult struct {
	index []sl1client.Presentation
	err   error
}

// warmIndexes reads each job's device index once, so keys fetched in parallel for
// one device do not each miss the cache and read it again.
func (f *sl1UtilFetch) warmIndexes(ctx context.Context, jobs []*sl1Job) {
	f.indexMu.Lock()
	if f.indexes == nil {
		f.indexes = map[string]sl1IndexResult{}
	}
	var ids []string
	for _, j := range jobs {
		if _, ok := f.indexes[j.device.ID]; !ok {
			f.indexes[j.device.ID] = sl1IndexResult{}
			ids = append(ids, j.device.ID)
		}
	}
	f.indexMu.Unlock()

	sem := make(chan struct{}, sl1FetchConcurrency)
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if !acquireSL1Slot(ctx, sem) {
				f.indexMu.Lock()
				f.indexes[id] = sl1IndexResult{err: ctx.Err()}
				f.indexMu.Unlock()
				return
			}
			defer func() { <-sem }()
			index, err := f.session.cachedPresentations(ctx, id)
			f.indexMu.Lock()
			f.indexes[id] = sl1IndexResult{index: index, err: err}
			f.indexMu.Unlock()
		}(id)
	}
	wg.Wait()
}

// sl1Points is one device's samples of one presentation, scaled: unix seconds → value.
type sl1Points map[int64]float64

// read fetches one presentation of one device. A missing presentation, or one with
// more than one index, is a note; a failed call is an error.
func (f *sl1UtilFetch) read(ctx context.Context, d sl1client.ClusterDevice, src sl1UtilSource) (sl1Points, string, error) {
	f.indexMu.Lock()
	warm := f.indexes[d.ID]
	f.indexMu.Unlock()
	index, err := warm.index, warm.err
	if index == nil && err == nil {
		index, err = f.session.cachedPresentations(ctx, d.ID)
	}
	if err != nil {
		return nil, "", err
	}
	var pres *sl1client.Presentation
	for i := range index {
		if index[i].App == src.App && index[i].Name == src.Pres {
			pres = &index[i]
			break
		}
	}
	if pres == nil {
		return nil, fmt.Sprintf("ScienceLogic SL1 collects no %s / %s for %s", src.App, src.Pres, d.Name), nil
	}
	callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
	defer cancel()
	series, err := f.session.src.PresentationData(callCtx, d.ID, pres.ID, f.begin, f.end)
	if err != nil {
		return nil, "", f.session.fail(err)
	}
	if len(series) > 1 {
		return nil, fmt.Sprintf("ScienceLogic SL1 returned %d series for %s / %s on %s; Nudgebee expects one total", len(series), src.App, src.Pres, d.Name), nil
	}
	m := sl1MetricFor(*pres)
	out := sl1Points{}
	for _, points := range series {
		for t, v := range points {
			out[t] = v * m.Scale
		}
	}
	return out, "", nil
}

// sl1Job is one (key, device) read.
type sl1Job struct {
	key    string
	device sl1client.ClusterDevice
	src    sl1UtilSource
	points sl1Points
	note   string
	err    error
}

// acquireSL1Slot takes a slot unless the request is cancelled, so a cancelled
// request reports that rather than SL1's "slot wait" error from deeper down. When
// a slot and the cancellation are ready together, select may take the slot, so
// the context is checked again and the slot given back.
func acquireSL1Slot(ctx context.Context, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	if ctx.Err() != nil {
		<-sem
		return false
	}
	return true
}

// run reads every job, sl1FetchConcurrency at a time; the client's per-integration
// slots bound it further.
func (f *sl1UtilFetch) run(ctx context.Context, jobs []*sl1Job) {
	f.warmIndexes(ctx, jobs)
	sem := make(chan struct{}, sl1FetchConcurrency)
	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		go func(j *sl1Job) {
			defer wg.Done()
			if !acquireSL1Slot(ctx, sem) {
				j.err = ctx.Err()
				return
			}
			defer func() { <-sem }()
			j.points, j.note, j.err = f.read(ctx, j.device, j.src)
		}(j)
	}
	wg.Wait()
}

// single answers keys read from one device, one series each.
func (f *sl1UtilFetch) single(ctx context.Context, d sl1client.ClusterDevice, keys []string, table map[UtilisationKey]sl1UtilSource) []QueryResult {
	var jobs []*sl1Job
	for _, k := range keys {
		if src, ok := table[UtilisationKey(k)]; ok {
			jobs = append(jobs, &sl1Job{key: k, device: d, src: src})
		}
	}
	f.run(ctx, jobs)
	out := make([]QueryResult, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, sl1JobResult(j.key, sl1DeviceQuery(j.device, j.src), []*sl1Job{j}, func(p []sl1Points) ([]Result, string) {
			return []Result{sl1Series(map[string]string{}, p[0])}, ""
		}))
	}
	return out
}

// sl1JobResult turns one key's jobs into its result: the first error or note wins,
// otherwise build makes the payload and may add a note.
func sl1JobResult(key, query string, jobs []*sl1Job, build func([]sl1Points) ([]Result, string)) QueryResult {
	qr := QueryResult{QueryKey: key, Query: query, Payload: []Result{}}
	points := make([]sl1Points, 0, len(jobs))
	for _, j := range jobs {
		if j.err != nil {
			msg := j.err.Error()
			qr.Error, qr.Note = &msg, "Query failed: "+msg
			return qr
		}
		if j.note != "" {
			qr.Note = j.note
			return qr
		}
		points = append(points, j.points)
	}
	payload, note := build(points)
	if len(payload) > 0 && len(payload[0].Timestamps) > 0 {
		qr.Payload = payload
	}
	qr.Note = note
	return qr
}

func sl1DeviceQuery(d sl1client.ClusterDevice, src sl1UtilSource) string {
	return fmt.Sprintf("sl1 %s %s (id %s) · %s / %s", strings.ToLower(d.Kind), d.Name, d.ID, src.App, src.Pres)
}

// workload answers the controller's keys.
func (f *sl1UtilFetch) workload(ctx context.Context, cluster sl1client.Cluster, meta RequestMetadata, keys []string) []QueryResult {
	kind := strings.ToLower(strings.TrimSpace(meta.Kind))
	if kind == "" {
		kind = "workload"
	}
	kinds := sl1ControllerKinds[kind]
	var matches []sl1client.ClusterDevice
	for _, d := range cluster.Devices {
		if d.Name == meta.Name && d.Parent == meta.Namespace && sl1KindIn(d.Kind, kinds) {
			matches = append(matches, d)
		}
	}
	switch len(matches) {
	case 0:
		miss := fmt.Sprintf("ScienceLogic SL1 has no %s named %s in namespace %s on cluster %s", kind, meta.Name, meta.Namespace, cluster.Root.Name)
		if cluster.Truncated {
			miss += fmt.Sprintf(" among the first %d devices; %s", sl1client.MaxClusterDevices, sl1TruncatedNote(cluster))
		}
		return sl1UtilisationNotes(keys, miss).Results
	case 1:
	default:
		return sl1UtilisationNotes(keys, fmt.Sprintf("ScienceLogic SL1 has %d controllers named %s in namespace %s on cluster %s; set the workload's kind", len(matches), meta.Name, meta.Namespace, cluster.Root.Name)).Results
	}
	d := matches[0]
	table := sl1WorkloadKeys
	// Daemon sets and jobs have no replica count.
	if d.Kind != "Deployment" && d.Kind != "Stateful Set" {
		table = make(map[UtilisationKey]sl1UtilSource, len(sl1WorkloadKeys))
		for k, v := range sl1WorkloadKeys {
			if k != KeyReplicaDefined && k != KeyReplicaReady {
				table[k] = v
			}
		}
	}
	return f.single(ctx, d, keys, table)
}

func sl1KindIn(kind string, kinds []string) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// sl1Nodes is the cluster's node devices, by name.
func sl1Nodes(cluster sl1client.Cluster) []sl1client.ClusterDevice {
	var nodes []sl1client.ClusterDevice
	for _, d := range cluster.Devices {
		// The PowerPack names node kinds "Master Node", "Worker Node" and so on.
		if strings.HasSuffix(d.Kind, "Node") {
			nodes = append(nodes, d)
		}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	return nodes
}

// sl1MatchNodes keeps the nodes whose name the request names. The node list sends
// a regex ("n1.*|n2.*"); a name that is not a valid one on its own (an unbalanced
// ")" would escape the anchors) is matched exactly.
func sl1MatchNodes(nodes []sl1client.ClusterDevice, nodeName string) []sl1client.ClusterDevice {
	var re *regexp.Regexp
	_, err := regexp.Compile(nodeName)
	if err == nil {
		re, err = regexp.Compile("^(?:" + nodeName + ")$")
	}
	var out []sl1client.ClusterDevice
	for _, n := range nodes {
		if (err == nil && re.MatchString(n.Name)) || n.Name == nodeName {
			out = append(out, n)
		}
	}
	return out
}

const sl1NoNodeNamed = "ScienceLogic SL1 matches Kubernetes nodes by name, and this request names none"

// nodes answers node-scoped keys for the named nodes. With no node named, as the
// node trends page asks, only active_nodes is answered, over every node, as
// SolarWinds does; the other keys get a note.
func (f *sl1UtilFetch) nodes(ctx context.Context, cluster sl1client.Cluster, nodeName string, keys []string) []QueryResult {
	truncated := sl1TruncatedNote(cluster)
	var unnamed []QueryResult
	matched := sl1Nodes(cluster)
	if strings.TrimSpace(nodeName) == "" {
		var active []string
		for _, k := range keys {
			if UtilisationKey(k) == KeyActiveNodes {
				active = append(active, k)
			} else {
				unnamed = append(unnamed, QueryResult{QueryKey: k, Payload: []Result{}, Note: sl1NoNodeNamed})
			}
		}
		if len(active) == 0 {
			return unnamed
		}
		keys = active
	} else {
		matched = sl1MatchNodes(matched, nodeName)
	}
	if len(matched) == 0 {
		miss := fmt.Sprintf("ScienceLogic SL1 has no node named %s on cluster %s", nodeName, cluster.Root.Name)
		if strings.TrimSpace(nodeName) == "" {
			miss = fmt.Sprintf("ScienceLogic SL1 lists no nodes on cluster %s", cluster.Root.Name)
		}
		if truncated != "" {
			miss += "; " + truncated
		}
		return append(sl1UtilisationNotes(keys, miss).Results, unnamed...)
	}
	capNote := ""
	if len(matched) > sl1MaxUtilNodes {
		matched, capNote = matched[:sl1MaxUtilNodes], fmt.Sprintf("only the first %d nodes are read from ScienceLogic SL1", sl1MaxUtilNodes)
	}
	results := f.perNode(ctx, matched, keys, sl1NodeKeys)
	results = append(results, f.nodeCapacity(ctx, matched, keys)...)
	results = append(results, f.activeNodes(ctx, matched, keys)...)
	for i := range results {
		sl1AddNote(&results[i], capNote)
		sl1AddNote(&results[i], truncated)
	}
	return append(results, unnamed...)
}

// activeNodes answers active_nodes as Prometheus's kube_node_info: one series per
// node, value 1, while the node reports. SL1 polls each node on its own clock, so
// the series sit on a shared grid (the slowest node's poll interval) and the page,
// which counts nodes per timestamp, sees them line up.
func (f *sl1UtilFetch) activeNodes(ctx context.Context, nodes []sl1client.ClusterDevice, keys []string) []QueryResult {
	var key string
	for _, k := range keys {
		if UtilisationKey(k) == KeyActiveNodes {
			key = k
		}
	}
	if key == "" {
		return nil
	}
	src := sl1UtilSource{sl1K8sNode, sl1NodeCPU}
	jobs := make([]*sl1Job, 0, len(nodes))
	for _, n := range nodes {
		jobs = append(jobs, &sl1Job{key: key, device: n, src: src})
	}
	f.run(ctx, jobs)
	query := fmt.Sprintf("sl1 %d node(s) of %s · polls of %s / %s", len(nodes), nodes[0].Name, src.App, src.Pres)
	return []QueryResult{sl1ActiveNodesResult(key, query, jobs)}
}

// sl1PresenceSlots marks the grid slots a node was reporting in: each poll's slot,
// and every slot between two polls at most two grid steps apart, so a poll that
// drifts across a slot boundary (899 s, then 1201 s) does not leave a hole and
// dip the node count. A longer gap is an outage and stays empty.
func sl1PresenceSlots(points sl1Points, grid int64) sl1Points {
	ts := make([]int64, 0, len(points))
	for t := range points {
		ts = append(ts, t)
	}
	slices.Sort(ts)
	slots := sl1Points{}
	for i, t := range ts {
		slots[t-t%grid] = 1
		if i+1 < len(ts) && ts[i+1]-t <= 2*grid {
			for s := t - t%grid; s < ts[i+1]-ts[i+1]%grid; s += grid {
				slots[s] = 1
			}
		}
	}
	return slots
}

// sl1ActiveNodesResult builds active_nodes from each node's polls. A node SL1
// cannot read is left out and counted in the note, so one bad node does not hide
// the others; the key fails only when every node failed.
func sl1ActiveNodesResult(key, query string, jobs []*sl1Job) QueryResult {
	qr := QueryResult{QueryKey: key, Query: query, Payload: []Result{}}
	grid := int64(60)
	failed, skipped := 0, 0
	var firstErr error
	for _, j := range jobs {
		switch {
		case j.err != nil:
			failed++
			if firstErr == nil {
				firstErr = j.err
			}
		case j.note != "":
			skipped++
		default:
			if g := sl1MedianGap(j.points); g > grid {
				grid = g
			}
		}
	}
	if failed == len(jobs) && firstErr != nil {
		msg := firstErr.Error()
		qr.Error, qr.Note = &msg, "Query failed: "+msg
		return qr
	}
	for _, j := range jobs {
		if j.err != nil || j.note != "" || len(j.points) == 0 {
			continue
		}
		qr.Payload = append(qr.Payload, sl1Series(map[string]string{"node": j.device.Name}, sl1PresenceSlots(j.points, grid)))
	}
	var notes []string
	if skipped > 0 {
		notes = append(notes, fmt.Sprintf("%d of %d nodes have no %s / %s in ScienceLogic SL1 and are not counted", skipped, len(jobs), sl1K8sNode, sl1NodeCPU))
	}
	if failed > 0 {
		notes = append(notes, fmt.Sprintf("%d of %d nodes could not be read: %v", failed, len(jobs), firstErr))
	}
	qr.Note = strings.Join(notes, "; ")
	return qr
}

// nodeCapacity estimates each node's size, which SL1 does not report, from usage
// and the utilisation SL1 computes against that size: the median, over polls, of
// usage ÷ utilisation, stamped on every usage poll. A poll whose utilisation is
// under sl1MinCapacityPct is skipped, as dividing by it magnifies rounding.
func (f *sl1UtilFetch) nodeCapacity(ctx context.Context, nodes []sl1client.ClusterDevice, keys []string) []QueryResult {
	type keyJobs struct {
		key   string
		jobs  []*sl1Job // per node: usage, then utilisation
		sizes []*sl1Job // per node, memory only: the measured size
	}
	var order []keyJobs
	var all []*sl1Job
	for _, k := range keys {
		pres, ok := sl1NodeCapacityKeys[UtilisationKey(k)]
		if !ok {
			continue
		}
		kj := keyJobs{key: k}
		for _, n := range nodes {
			usage := &sl1Job{key: k, device: n, src: sl1UtilSource{sl1K8sNode, pres[0]}}
			pct := &sl1Job{key: k, device: n, src: sl1UtilSource{sl1K8sNode, pres[1]}}
			kj.jobs = append(kj.jobs, usage, pct)
			all = append(all, usage, pct)
			if UtilisationKey(k) == KeyMemTotal {
				size := &sl1Job{key: k, device: n, src: sl1NodeMemorySize}
				kj.sizes = append(kj.sizes, size)
				all = append(all, size)
			}
		}
		order = append(order, kj)
	}
	if len(order) == 0 {
		return nil
	}
	f.run(ctx, all)
	out := make([]QueryResult, 0, len(order))
	for _, kj := range order {
		pres := sl1NodeCapacityKeys[UtilisationKey(kj.key)]
		query := fmt.Sprintf("sl1 %d node(s) of %s · %s / %s ÷ %s", len(nodes), nodes[0].Name, sl1K8sNode, pres[0], pres[1])
		if kj.sizes != nil {
			query += fmt.Sprintf(", or %s / %s", sl1NodeMemorySize.App, sl1NodeMemorySize.Pres)
		}
		out = append(out, sl1CapacityResult(kj.key, query, kj.jobs, kj.sizes))
	}
	return out
}

// sl1CapacityResult answers each node on its own: a node with a measured size
// (sizes, memory only) uses it; the others are estimated, and a node SL1 can do
// neither for is named in the note.
func sl1CapacityResult(key, query string, jobs, sizes []*sl1Job) QueryResult {
	qr := QueryResult{QueryKey: key, Query: query, Payload: []Result{}}
	var series []Result
	var notes []string
	var firstErr error
	failed, idle, empty, measured, sizeFailed := 0, 0, 0, 0, 0
	for i := 0; i+1 < len(jobs); i += 2 {
		usage, pct := jobs[i], jobs[i+1]
		if sizes != nil {
			size := sizes[i/2]
			if size.err == nil && size.note == "" && len(size.points) > 0 {
				series = append(series, sl1Series(map[string]string{"node": size.device.Name}, size.points))
				measured++
				continue
			}
			if size.err != nil {
				sizeFailed++
			}
		}
		switch {
		case usage.err != nil || pct.err != nil:
			if firstErr == nil {
				firstErr = usage.err
				if firstErr == nil {
					firstErr = pct.err
				}
			}
			failed++
			continue
		case usage.note != "":
			notes = append(notes, usage.note)
			continue
		case pct.note != "":
			notes = append(notes, pct.note)
			continue
		case len(usage.points) == 0 || len(pct.points) == 0:
			empty++
			continue
		}
		capacity, ok := sl1Capacity(usage.points, pct.points)
		if !ok {
			idle++
			continue
		}
		stamped := sl1Points{}
		for t := range usage.points {
			stamped[t] = capacity
		}
		series = append(series, sl1Series(map[string]string{"node": usage.device.Name}, stamped))
	}
	nodes := len(jobs) / 2
	if failed == nodes && firstErr != nil {
		msg := firstErr.Error()
		qr.Error, qr.Note = &msg, "Query failed: "+msg
		return qr
	}
	if len(series) > 0 {
		qr.Payload = series
		var lead []string
		if measured > 0 {
			lead = append(lead, sl1MeasuredMemoryNote)
		}
		if len(series) > measured {
			lead = append(lead, sl1CapacityNote)
		}
		notes = append(lead, notes...)
	}
	if idle > 0 {
		if idle == nodes {
			notes = append(notes, sl1TooIdleNote)
		} else {
			notes = append(notes, fmt.Sprintf("%d of %d nodes too idle to estimate capacity", idle, nodes))
		}
	}
	if empty > 0 {
		notes = append(notes, fmt.Sprintf("%d of %d nodes have no samples in this window", empty, nodes))
	}
	if failed > 0 {
		notes = append(notes, fmt.Sprintf("%d of %d nodes could not be read: %v", failed, nodes, firstErr))
	}
	if sizeFailed > 0 {
		notes = append(notes, fmt.Sprintf("%d of %d nodes' %s could not be read, so they were estimated", sizeFailed, nodes, sl1NodeMemorySize.Pres))
	}
	qr.Note = strings.Join(notes, "; ")
	return qr
}

// sl1Capacity is the median of usage ÷ (utilisation/100) over usage polls paired
// with the nearest utilisation poll within one polling interval.
func sl1Capacity(usage, pct sl1Points) (float64, bool) {
	if len(usage) == 0 || len(pct) == 0 {
		return 0, false
	}
	pts := make([]int64, 0, len(pct))
	for t := range pct {
		pts = append(pts, t)
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i] < pts[j] })
	width := int64(60)
	if g := sl1MedianGap(pct); g > width {
		width = g
	}
	var ratios []float64
	for t, u := range usage {
		nearest, found := sl1Nearest(pts, t)
		if !found || absInt64(nearest-t) > width {
			continue
		}
		p := pct[nearest]
		if p < sl1MinCapacityPct {
			continue
		}
		ratios = append(ratios, u/(p/100))
	}
	if len(ratios) == 0 {
		return 0, false
	}
	sort.Float64s(ratios)
	mid := len(ratios) / 2
	if len(ratios)%2 == 1 {
		return ratios[mid], true
	}
	return (ratios[mid-1] + ratios[mid]) / 2, true
}

// perNode reads each key from every node: the _line keys keep a series per node,
// the rest are summed per poll.
func (f *sl1UtilFetch) perNode(ctx context.Context, nodes []sl1client.ClusterDevice, keys []string, table map[UtilisationKey]sl1UtilSource) []QueryResult {
	byKey := map[string][]*sl1Job{}
	var all []*sl1Job
	var order []string
	for _, k := range keys {
		src, ok := table[UtilisationKey(k)]
		if !ok {
			continue
		}
		order = append(order, k)
		for _, n := range nodes {
			j := &sl1Job{key: k, device: n, src: src}
			byKey[k] = append(byKey[k], j)
			all = append(all, j)
		}
	}
	f.run(ctx, all)
	out := make([]QueryResult, 0, len(order))
	for _, k := range order {
		jobs := byKey[k]
		query := fmt.Sprintf("sl1 %d node(s) of %s · %s / %s", len(jobs), nodes[0].Name, jobs[0].src.App, jobs[0].src.Pres)
		percent := UtilisationKey(k) == KeyCPUUsagePercent || UtilisationKey(k) == KeyMemoryUsagePercent
		perNode := percent || UtilisationKey(k) == KeyCPUUsageLine || UtilisationKey(k) == KeyMemoryUsageLine
		out = append(out, sl1JobResult(k, query, jobs, func(points []sl1Points) ([]Result, string) {
			if !perNode {
				sum, missing := sumSL1Polls(points)
				note := ""
				if missing > 0 {
					note = fmt.Sprintf("ScienceLogic SL1 has no samples in this window for %d of %d nodes; the sum leaves them out", missing, len(points))
				}
				return []Result{sl1Series(map[string]string{}, sum)}, note
			}
			series := make([]Result, 0, len(points))
			for i, p := range points {
				if len(p) > 0 {
					labels := map[string]string{"node": jobs[i].device.Name}
					if percent {
						labels["unit"] = "%"
					}
					series = append(series, sl1Series(labels, p))
				}
			}
			return series, ""
		}))
	}
	return out
}

// cluster answers cluster keys: totals from the cluster's own device, usage from
// the sum of its nodes.
func (f *sl1UtilFetch) cluster(ctx context.Context, cluster sl1client.Cluster, keys []string) []QueryResult {
	results := f.single(ctx, cluster.Root, keys, sl1ClusterKeys)

	byPres := map[string][]string{}
	for _, k := range keys {
		if s, ok := sl1ClusterNodeKeys[UtilisationKey(k)]; ok {
			byPres[s.Pres] = append(byPres[s.Pres], k)
		}
	}
	if len(byPres) == 0 {
		return results
	}
	truncated := sl1TruncatedNote(cluster)
	nodes := sl1Nodes(cluster)
	if len(nodes) == 0 {
		none := fmt.Sprintf("ScienceLogic SL1 has no nodes under cluster %s", cluster.Root.Name)
		if truncated != "" {
			none += "; " + truncated
		}
		for _, ks := range byPres {
			results = append(results, sl1UtilisationNotes(ks, none).Results...)
		}
		return results
	}
	capNote := ""
	if len(nodes) > sl1MaxUtilNodes {
		nodes, capNote = nodes[:sl1MaxUtilNodes], fmt.Sprintf("only the first %d nodes are read from ScienceLogic SL1", sl1MaxUtilNodes)
	}
	// One read per presentation, shared by every key computed from it.
	for _, pres := range []string{sl1NodeCPU, sl1NodeMemory} {
		ks := byPres[pres]
		if len(ks) == 0 {
			continue
		}
		summed := f.perNode(ctx, nodes, []string{ks[0]}, map[UtilisationKey]sl1UtilSource{UtilisationKey(ks[0]): {sl1K8sNode, pres}})[0]
		for _, k := range ks {
			r := summed
			r.QueryKey = k
			r.Payload = sl1OverWindow(summed.Payload, sl1ClusterNodeKeys[UtilisationKey(k)].Over)
			sl1AddNote(&r, capNote)
			sl1AddNote(&r, truncated)
			results = append(results, r)
		}
	}
	return results
}

// sl1OverWindow reduces a series to one point at its last poll, or keeps it when
// no reduction is asked for. It always returns a new slice: several keys share one
// read, and later steps trim each key's series in place.
func sl1OverWindow(payload []Result, over ParsedAggregate) []Result {
	if over.Name == "" {
		return append([]Result{}, payload...)
	}
	out := make([]Result, 0, len(payload))
	for _, r := range payload {
		value, ok := reduceOverTime(r.Values, over)
		if !ok || len(r.Timestamps) == 0 {
			continue
		}
		out = append(out, Result{Metric: r.Metric, Timestamps: []int64{r.Timestamps[len(r.Timestamps)-1]}, Values: []float64{value}})
	}
	return out
}

// sumSL1Polls adds several devices' samples poll by poll. SL1 polls each device on
// its own clock, so every poll of the device with the fewest samples is matched with
// each other device's nearest sample within one polling interval, and stamped with
// its own time. A poll some device has no sample near is left out, so a device that
// missed a poll never shows as a dip. Devices with no samples at all are left out of
// the sum and counted in the second result.
func sumSL1Polls(points []sl1Points) (sl1Points, int) {
	var have [][]int64
	var series []sl1Points
	missing := 0
	for _, p := range points {
		if len(p) == 0 {
			missing++
			continue
		}
		ts := make([]int64, 0, len(p))
		for t := range p {
			ts = append(ts, t)
		}
		sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
		have, series = append(have, ts), append(series, p)
	}
	switch len(series) {
	case 0:
		return sl1Points{}, missing
	case 1:
		return series[0], missing
	}
	width := int64(60)
	ref := 0
	for i, p := range series {
		if g := sl1MedianGap(p); g > width {
			width = g
		}
		if len(have[i]) < len(have[ref]) {
			ref = i
		}
	}
	out := sl1Points{}
	for _, t := range have[ref] {
		sum, ok := 0.0, true
		for i, ts := range have {
			nearest, found := sl1Nearest(ts, t)
			if !found || absInt64(nearest-t) > width {
				ok = false
				break
			}
			sum += series[i][nearest]
		}
		if ok {
			out[t] = sum
		}
	}
	return out, missing
}

// sl1Nearest is the sample time in sorted ts closest to t.
func sl1Nearest(ts []int64, t int64) (int64, bool) {
	if len(ts) == 0 {
		return 0, false
	}
	i := sort.Search(len(ts), func(i int) bool { return ts[i] >= t })
	switch {
	case i == 0:
		return ts[0], true
	case i == len(ts):
		return ts[len(ts)-1], true
	case ts[i]-t < t-ts[i-1]:
		return ts[i], true
	}
	return ts[i-1], true
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func sl1MedianGap(p sl1Points) int64 {
	ts := make([]int64, 0, len(p))
	for t := range p {
		ts = append(ts, t)
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
	var gaps []int64
	for i := 1; i < len(ts); i++ {
		gaps = append(gaps, ts[i]-ts[i-1])
	}
	if len(gaps) == 0 {
		return 0
	}
	sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
	return gaps[len(gaps)/2]
}

// sl1Series is one chart series, oldest first.
func sl1Series(labels map[string]string, p sl1Points) Result {
	ts := make([]int64, 0, len(p))
	for t := range p {
		ts = append(ts, t)
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
	vals := make([]float64, len(ts))
	for i, t := range ts {
		vals[i] = p[t]
	}
	return Result{Metric: labels, Timestamps: ts, Values: vals}
}
