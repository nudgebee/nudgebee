package observability

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/internal/database"
	"nudgebee/services/relay"
)

// vm_host_snapshot gives an alert on a self-hosted VM the evidence a metrics or
// logs store would: what the host is doing now (load, CPU, memory, disk, the
// busiest processes) and what it did since shortly before the alert (system
// errors, kernel out-of-memory kills, processes started, sar history) (#42510).
//
// A VM alert gets no host evidence from any provider today: the `metrics`
// auto-action builds only Kubernetes-workload queries, so even a provider that
// monitors the VM (Orion, say) answers nothing for it. Until `metrics` gains a VM
// path (#40582/#40583), this action is the only host evidence a VM alert gets,
// so it runs for every VM account. TestVMSnapshotRunsBecauseMetricsHasNoVMPath
// fails when that changes, and then this should step aside for a provider that
// covers the VM.
// It reaches the VM the way the investigation's `vm_execute` does: the account's
// own SSH datasource on its VM agent, relay `ssh_command`. The command is a fixed
// string in this file; the only value put into it is a whole number of minutes
// computed here, and nothing from the event, a user or a model reaches it.
//
// When no snapshot can be taken (no SSH login covers the VM, the VM is Windows,
// the login failed) the card says why, so "SSH is not set up" and "it failed"
// do not both look like a missing card.
func init() {
	playbooks.RegisterAction(vmSnapshotActionName, &vmHostSnapshotAction{})
}

const (
	vmSnapshotActionName = "vm_host_snapshot"
	vmSnapshotTitle      = "Host snapshot"
	// vmSnapshotTimeout bounds the command on the VM; the relay waits a little
	// longer for the agent's answer (BuildProxySSHActionParams adds 5s).
	vmSnapshotTimeout = 15 * time.Second
	// vmSnapshotCooldown keeps an alert storm on one VM to one SSH login: every
	// alert in the storm would show the same host anyway.
	vmSnapshotCooldown = 2 * time.Minute
	// vmSnapshotBreaker stops an account whose agent or VMs are unreachable from
	// holding the shared enrichment consumer for the timeout on every event.
	vmSnapshotBreaker = 5 * time.Minute
	// vmSnapshotMinBudget is the least enrichment budget worth starting a login
	// for; with less left the call would be cut off mid-command.
	vmSnapshotMinBudget = 5 * time.Second
	// vmSnapshotErrorLines caps the journal section; a line is cut at
	// vmSnapshotLineChars.
	vmSnapshotErrorLines = 30
	vmSnapshotLineChars  = 300
	// The look-back sections cover from vmSnapshotLeadIn before the alert
	// started, at least vmSnapshotMinLookback and at most vmSnapshotMaxLookback
	// minutes.
	vmSnapshotLeadIn      = 10 * time.Minute
	vmSnapshotMinLookback = 30
	vmSnapshotMaxLookback = 360
)

// vmSnapshotCommandTemplate is read-only and POSIX sh. Each section starts with
// a marker line so the output parses without relying on any tool's format.
// vmSnapshotLookbackToken is replaced by a whole number of minutes.
const (
	vmSnapshotLookbackToken = "NB_LOOKBACK_MIN"
	vmSnapshotOOMPattern    = `out of memory|oom-kill|killed process`
)

const vmSnapshotCommandTemplate = `export LC_ALL=C; nb_m=` + vmSnapshotLookbackToken + `; ` +
	// A user outside root/adm/systemd-journal/wheel sees only its own journal,
	// with exit 0, so membership is checked once up front, on whole group names
	// (grep -w would take "web-adm" for adm); the *_source sections then tell the
	// card "nothing found" apart from "could not read it".
	`nb_priv=0; if command -v journalctl >/dev/null 2>&1; then [ "$(id -u)" = 0 ] && nb_priv=1; ` +
	`for nb_g in $(id -Gn 2>/dev/null); do case "$nb_g" in adm|systemd-journal|wheel) nb_priv=1;; esac; done; fi; ` +
	`echo '==nb:uptime=='; uptime; ` +
	`echo '==nb:cores=='; nproc 2>/dev/null; ` +
	`echo '==nb:cpu_stat=='; head -n 1 /proc/stat 2>/dev/null; sleep 1; head -n 1 /proc/stat 2>/dev/null; ` +
	`echo '==nb:memory=='; free -m; ` +
	`echo '==nb:disk=='; df -hP -x tmpfs -x devtmpfs -x squashfs -x overlay -x efivarfs 2>/dev/null; ` +
	`echo '==nb:top_memory=='; ps -eo pid,user,pcpu,pmem,rss,comm --sort=-pmem 2>/dev/null | head -n 9; ` +
	`echo '==nb:top_cpu=='; ps -eo pid,user,pcpu,pmem,rss,comm --sort=-pcpu 2>/dev/null | head -n 6; ` +
	`echo '==nb:errors=='; nb_src=unreadable; ` +
	`if [ "$nb_priv" = 1 ]; then journalctl -q -p err --since "-$nb_m min" -n 30 --no-pager -o short-iso 2>/dev/null && nb_src=journal; ` +
	`elif [ -r /var/log/syslog ]; then tail -n 30 /var/log/syslog; nb_src=syslog; ` +
	`elif [ -r /var/log/messages ]; then tail -n 30 /var/log/messages; nb_src=messages; fi; ` +
	`echo '==nb:errors_source=='; echo "$nb_src"; ` +
	// A kernel out-of-memory kill names the process it killed, which the host's
	// state afterwards no longer shows.
	`echo '==nb:oom=='; nb_osrc=unreadable; ` +
	`if [ "$nb_priv" = 1 ]; then journalctl -q -k --since "-$nb_m min" --no-pager -o short-iso 2>/dev/null | grep -iE '` + vmSnapshotOOMPattern + `' | tail -n 10; nb_osrc=journal; ` +
	`elif [ -r /var/log/kern.log ]; then tail -n 5000 /var/log/kern.log | grep -iE '` + vmSnapshotOOMPattern + `' | tail -n 10; nb_osrc=kern.log; ` +
	`elif [ -r /var/log/messages ]; then tail -n 5000 /var/log/messages | grep -iE '` + vmSnapshotOOMPattern + `' | tail -n 10; nb_osrc=messages; fi; ` +
	`echo '==nb:oom_source=='; echo "$nb_osrc"; ` +
	// Processes started in the window, which catches a cron or backup job still
	// running. This SSH session's own processes (its session, and the sshd
	// processes of a login under a minute old) and kernel threads are left out.
	`echo '==nb:new_processes=='; nb_sid=$(ps -o sid= -p $$ 2>/dev/null | tr -d ' '); ` +
	`ps -eo pid,ppid,sid,etimes,user,pcpu,pmem,comm --sort=-pmem 2>/dev/null | ` +
	`awk -v s=$((nb_m*60)) -v me="$nb_sid" 'NR==1{print "    PID   AGE_S USER        %CPU %MEM COMMAND";next} ` +
	`$4<=s && $3!=me && $2!=2 && $1!=2 && !($8=="sshd" && $4<60) {c=$8; for(i=9;i<=NF;i++)c=c" "$i; printf "%7s %7s %-10s %5s %4s %s\n",$1,$4,$5,$6,$7,c}' | head -n 16; ` +
	// sar, when sysstat is installed and collecting, has the CPU and memory
	// history before the alert. -s takes a time of day, so a window crossing
	// midnight shows nothing.
	`echo '==nb:sar=='; if command -v sar >/dev/null 2>&1; then nb_st=$(date -d "-$nb_m min" +%H:%M:%S 2>/dev/null) || nb_st=00:00:00; ` +
	`for nb_o in -u -r; do sar $nb_o -s "$nb_st" 2>/dev/null | awk 'NF{n++;l[n]=$0} END{if(n<3)exit; print l[2]; s=n-8; if(s<3)s=3; for(i=s;i<=n;i++)print l[i]; print ""}'; done; fi; ` +
	// Every process name (comm only, never arguments), so the card can say
	// whether a process an alert names is running.
	`echo '==nb:processes=='; ps -eo comm= 2>/dev/null | sort -u | head -n 2000`

// vmSnapshotCommand is the command with its look-back window filled in.
func vmSnapshotCommand(lookbackMin int) string {
	return strings.Replace(vmSnapshotCommandTemplate, vmSnapshotLookbackToken, strconv.Itoa(lookbackMin), 1)
}

// vmSnapshotLookback is the window, in minutes, the look-back sections cover:
// from vmSnapshotLeadIn before the alert started, clamped.
func vmSnapshotLookback(alertStart *time.Time, now time.Time) int {
	minutes := vmSnapshotMinLookback
	if alertStart != nil && !alertStart.IsZero() {
		minutes = int(math.Ceil(now.Sub(alertStart.Add(-vmSnapshotLeadIn)).Minutes()))
	}
	return max(vmSnapshotMinLookback, min(vmSnapshotMaxLookback, minutes))
}

type vmHostSnapshotAction struct{}

// Indirections for tests.
var (
	vmSnapshotExecuteFn                      = relay.ExecuteProxySingleAttempt
	vmSnapshotTargetFn                       = vmSnapshotTarget
	vmSnapshotNow                            = time.Now
	vmSnapshotGates     vmSnapshotGateChecks = vmSnapshotDefaultGates{}
)

// vmSnapshotGateChecks is the account-level question CanAutoExecute asks, so
// tests can answer it without a database.
type vmSnapshotGateChecks interface {
	isVMAccount(tenantID, accountID string) bool
}

type vmSnapshotDefaultGates struct{}

func (vmSnapshotDefaultGates) isVMAccount(tenantID, accountID string) bool {
	return vmAccountTypes.isVM(tenantID, accountID)
}

func (a *vmHostSnapshotAction) CanAutoExecute(ctx playbooks.PlaybookActionContext) bool {
	return vmSnapshotEligible(ctx, vmSnapshotGates, vmSnapshotLimits, vmSnapshotNow())
}

// vmSnapshotEligible orders the checks cheapest first: the event shape, then
// the cached account type. It does not look at the
// event's status: an alert that has already ended is when people most want to
// know what happened, and the card says it has ended.
func vmSnapshotEligible(ctx playbooks.PlaybookActionContext, gates vmSnapshotGateChecks, limits *vmSnapshotLimiter, now time.Time) bool {
	ev := ctx.GetEvent()
	tenantID, accountID := ctx.GetTenantId(), ctx.GetAccountId()
	if ev.CloudResourceId == "" || tenantID == "" || accountID == "" {
		return false
	}
	if !gates.isVMAccount(tenantID, accountID) {
		return false
	}
	// Check and claim in one step, so a burst of alerts on one VM yields one
	// snapshot rather than one per alert that passed the check together.
	if reason := limits.acquire(accountID, ev.CloudResourceId, ev.EventId, now); reason != "" {
		logger := ctx.GetLogger()
		if logger != nil {
			logger.Info("vm_host_snapshot: skipped", "reason", reason, "account_id", accountID, "cloud_resource_id", ev.CloudResourceId)
		}
		return false
	}
	return true
}

// AutoExecute logs in only when it has to. A second alert on a VM within the
// cooldown gets the card the first one got; a VM or account held off after a
// failure gets the reason, with no login.
func (a *vmHostSnapshotAction) AutoExecute(ctx playbooks.PlaybookActionContext) (playbooks.PlaybookActionResponse, error) {
	ev := ctx.GetEvent()
	now := vmSnapshotNow()
	r, notice, run := vmSnapshotLimits.next(ctx.GetAccountId(), ev.CloudResourceId, ev.EventId, now)
	switch {
	case !r.captured.IsZero():
		vmSnapshotAudit(ctx, vmSnapshotRun{resourceID: ev.CloudResourceId, vm: r.vm, host: r.host, started: now}, "reused", nil)
		if r.notice != "" {
			return newVMSnapshotCard(r.notice), nil
		}
		return newVMSnapshotCard(renderVMSnapshot(r.snap, r.vm, r.host, r.captured, vmSnapshotAlertFrom(ev))), nil
	case notice != "":
		vmSnapshotAudit(ctx, vmSnapshotRun{resourceID: ev.CloudResourceId, started: now}, "held", nil)
		return newVMSnapshotCard(notice), nil
	case !run:
		return nil, errors.New("vm_host_snapshot: another snapshot of this VM is in progress")
	}
	return a.Execute(ctx, map[string]any{})
}

// Execute takes the VM from the event, or from a `cloud_resource_id` param when
// run by hand (execute_action and playbooks pass an event with no VM link).
// Every outcome that says something about the VM is a card; only a failure on
// our side (a database error) is an error.
func (a *vmHostSnapshotAction) Execute(ctx playbooks.PlaybookActionContext, rawParams map[string]any) (playbooks.PlaybookActionResponse, error) {
	ev := ctx.GetEvent()
	if id, ok := rawParams["cloud_resource_id"].(string); ok && ev.CloudResourceId == "" {
		ev.CloudResourceId = strings.TrimSpace(id)
	}
	tenantID, accountID := ctx.GetTenantId(), ctx.GetAccountId()
	if ev.CloudResourceId == "" || tenantID == "" || accountID == "" {
		return nil, errors.New("vm_host_snapshot: event is not linked to a VM")
	}
	started := vmSnapshotNow()

	target, source, ip, err := vmSnapshotTargetFn(tenantID, accountID, ev.CloudResourceId)
	run := vmSnapshotRun{resourceID: ev.CloudResourceId, vm: target.Name, started: started}
	if err != nil {
		vmSnapshotAudit(ctx, run, "no_target", err)
		var skip vmSnapshotSkipError
		if errors.As(err, &skip) {
			notice := vmSnapshotNotice(skip.notice)
			vmSnapshotLimits.remember(ev.CloudResourceId, vmSnapshotRecent{notice: notice, vm: target.Name, captured: started})
			return newVMSnapshotCard(notice), nil
		}
		return nil, fmt.Errorf("vm_host_snapshot: %w", err)
	}

	alert := vmSnapshotAlertFrom(ev)
	lookback := vmSnapshotLookback(alert.start, started)
	req := playbooks.ProxySSHCommand{
		AccountID:     accountID,
		DatasourceKey: source.Key,
		AgentType:     source.Agent,
		Command:       vmSnapshotCommand(lookback),
		Host:          ip.String(),
		TimeoutMs:     int(vmSnapshotTimeout / time.Millisecond),
	}
	run.source, run.host = source.ID, ip.String()
	params, timeoutSec := playbooks.BuildProxySSHActionParams(req)
	// One timeout: the call's own, or what is left of the enrichment budget when
	// that is shorter. PlaybookActionContext carries no context.Context to derive
	// from, so the budget arrives as ev.Deadline instead.
	timeout := time.Duration(timeoutSec) * time.Second
	budgetBound := false
	if !ev.Deadline.IsZero() {
		if remaining := ev.Deadline.Sub(started); remaining < timeout {
			// Too little of the budget left to finish: not worth a login.
			if remaining < vmSnapshotMinBudget {
				vmSnapshotAudit(ctx, run, "skipped_budget", nil)
				return newVMSnapshotCard(vmSnapshotNotice("the event's enrichment ran out of time before an SSH login could finish.")), nil
			}
			timeout, budgetBound = remaining, true
		}
	}
	callCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	result, err := vmSnapshotExecuteFn(callCtx, accountID, "ssh_command", source.Key, params, timeoutSec, source.Agent)
	if err != nil {
		vmSnapshotAudit(ctx, run, "ssh_failed", err)
		failedAt := vmSnapshotNow()
		detail := vmSnapshotErrorDetail(err)
		switch {
		case errors.Is(err, relay.ErrProxyAgent):
			// The agent answered and this VM failed (off, refusing, bad key):
			// hold off this VM only, not its healthy neighbours.
			notice := vmSnapshotNotice(fmt.Sprintf("SSH to **%s** (%s) failed at %s: %s. This VM is not tried again until %s.",
				target.Name, ip, vmSnapshotClock(failedAt), detail, vmSnapshotClock(failedAt.Add(vmSnapshotLimits.breaker))))
			vmSnapshotLimits.holdVM(ev.CloudResourceId, failedAt, notice)
			return newVMSnapshotCard(notice), nil
		case budgetBound && callCtx.Err() != nil:
			// Ran out of the event's own budget: says nothing about the agent.
			return newVMSnapshotCard(vmSnapshotNotice(fmt.Sprintf("the event's enrichment ran out of time while waiting for **%s** (%s) to answer.", target.Name, ip))), nil
		default:
			// No answer from the relay or the agent: hold off the account.
			notice := vmSnapshotNotice(fmt.Sprintf("the VM agent for this account did not answer at %s (%s). Snapshots for this account's VMs resume at %s.",
				vmSnapshotClock(failedAt), detail, vmSnapshotClock(failedAt.Add(vmSnapshotLimits.breaker))))
			vmSnapshotLimits.trip(accountID, failedAt, notice)
			return newVMSnapshotCard(notice), nil
		}
	}

	stdout, _ := result["stdout"].(string)
	snap := parseVMSnapshot(stdout)
	if snap.empty() {
		stderr, _ := result["stderr"].(string)
		vmSnapshotAudit(ctx, run, "no_output", errors.New(strings.TrimSpace(stderr)))
		msg := fmt.Sprintf("the snapshot command on **%s** (%s) returned no output", target.Name, ip)
		if s := strings.Join(strings.Fields(stderr), " "); s != "" {
			msg += ": " + redactVMSnapshotLine(s)
		}
		notice := vmSnapshotNotice(msg + ".")
		vmSnapshotLimits.remember(ev.CloudResourceId, vmSnapshotRecent{notice: notice, vm: target.Name, host: ip.String(), captured: started})
		return newVMSnapshotCard(notice), nil
	}
	snap.lookbackMin = lookback
	vmSnapshotAudit(ctx, run, "ok", nil)
	vmSnapshotLimits.remember(ev.CloudResourceId, vmSnapshotRecent{snap: snap, vm: target.Name, host: ip.String(), captured: started})

	return newVMSnapshotCard(renderVMSnapshot(snap, target.Name, ip.String(), started, alert)), nil
}

// vmSnapshotNotice is the card body when there is no snapshot to show.
func vmSnapshotNotice(reason string) string {
	return "**No host snapshot:** " + reason + "\n"
}

// vmSnapshotErrorDetail is the relay error as a reader can use it: the
// proxy-agent prefix dropped, redacted and capped like a journal line.
func vmSnapshotErrorDetail(err error) string {
	msg := strings.TrimPrefix(err.Error(), relay.ErrProxyAgent.Error()+": ")
	msg = strings.TrimSuffix(strings.Join(strings.Fields(msg), " "), ".")
	if msg == "" {
		msg = "no detail"
	}
	return redactVMSnapshotLine(msg)
}

func vmSnapshotClock(t time.Time) string {
	return t.UTC().Format("15:04:05 UTC")
}

// vmSnapshotAudit records every snapshot run: an SSH login on a customer VM
// must be traceable from our side as well as theirs.
type vmSnapshotRun struct {
	resourceID, vm, source, host string
	started                      time.Time
}

func vmSnapshotAudit(ctx playbooks.PlaybookActionContext, run vmSnapshotRun, outcome string, err error) {
	logger := ctx.GetLogger()
	if logger == nil {
		return
	}
	args := []any{
		"tenant_id", ctx.GetTenantId(), "account_id", ctx.GetAccountId(), "event_id", ctx.GetEvent().EventId,
		"cloud_resource_id", run.resourceID, "vm", run.vm, "ssh_datasource", run.source, "host", run.host,
		"outcome", outcome, "duration_ms", vmSnapshotNow().Sub(run.started).Milliseconds(),
	}
	if err != nil && err.Error() != "" {
		args = append(args, "error", err.Error())
	}
	logger.Info("vm_host_snapshot: ran", args...)
}

// ---- Which VM and which SSH datasource --------------------------------------
//
// Ported from llm/llm-server/tools/tool_vm.go (vmAddresses, vmSSHAllows,
// chooseVMSSHSource and its two queries), so the snapshot reaches the host the
// investigation's vm_execute reaches. Both test suites run
// llm/llm-server/tools/testdata/vm_ssh_target.json, so the copies cannot drift
// apart. Explicit datasource choice is dropped: an automatic snapshot has no
// one to ask, so an ambiguous VM gets no snapshot. The Windows check is the
// snapshot's own: vm_execute's commands need not be shell.

const vmSnapshotInventorySQL = `SELECT name, resourse_id, meta FROM cloud_resourses
	WHERE id = $1 AND account = $2 AND tenant = $3 AND is_active IS TRUE AND type IN ('VM', 'compute-instance', 'Microsoft.Compute/virtualMachines', 'compute.googleapis.com/Instance')`

const vmSnapshotSSHSourcesSQL = `SELECT i.id::text AS id, i.name, i.labels,
	COALESCE((SELECT value FROM integration_config_values WHERE integration_id = i.id AND name = 'datasource_key'), '') AS datasource_key,
	COALESCE((SELECT value FROM integration_config_values WHERE integration_id = i.id AND name = 'agent_type'), 'proxy') AS agent_type
	FROM integrations i JOIN integrations_cloud_accounts ia ON ia.integration_id = i.id
	WHERE ia.cloud_account_id = $1 AND ia.tenant_id = $2 AND ia.link_role = 'own'
	AND i.tenant_id = $2 AND i.type = 'ssh' AND i.source = 'agent' AND i.status = 'enabled'
	AND EXISTS (SELECT 1 FROM integration_config_values WHERE integration_id = i.id AND name = 'connection_mode' AND value = 'vm_agent')`

type vmSnapshotVM struct {
	Name       string `db:"name"`
	ResourceID string `db:"resourse_id"`
	Meta       []byte `db:"meta"`
}

type vmSnapshotSSHSource struct {
	ID     string `db:"id"`
	Name   string `db:"name"`
	Labels []byte `db:"labels"`
	Key    string `db:"datasource_key"`
	Agent  string `db:"agent_type"`
}

var errNoVMSnapshotSSHSource = errors.New("no eligible account-linked SSH datasource covers this VM")

// vmSnapshotSkipError is a reason this VM gets no snapshot that the card shows,
// as opposed to a failure on our side.
type vmSnapshotSkipError struct{ notice string }

func (e vmSnapshotSkipError) Error() string { return e.notice }

func vmSnapshotTarget(tenantID, accountID, resourceID string) (vmSnapshotVM, vmSnapshotSSHSource, netip.Addr, error) {
	var target vmSnapshotVM
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return target, vmSnapshotSSHSource{}, netip.Addr{}, err
	}
	err = dbms.Db.Get(&target, vmSnapshotInventorySQL,
		resourceID, accountID, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return target, vmSnapshotSSHSource{}, netip.Addr{}, vmSnapshotSkipError{"this VM is not in the account's active inventory."}
	}
	if err != nil {
		return target, vmSnapshotSSHSource{}, netip.Addr{}, fmt.Errorf("VM inventory lookup: %w", err)
	}
	if vmSnapshotIsWindows(target.Meta) {
		return target, vmSnapshotSSHSource{}, netip.Addr{}, vmSnapshotSkipError{fmt.Sprintf("**%s** runs Windows, and the snapshot command is for Linux.", target.Name)}
	}
	addresses, err := vmSnapshotAddresses(target)
	if err != nil {
		return target, vmSnapshotSSHSource{}, netip.Addr{}, vmSnapshotSkipError{fmt.Sprintf("the inventory has no IP address for **%s**.", target.Name)}
	}
	var sources []vmSnapshotSSHSource
	err = dbms.Db.Select(&sources, vmSnapshotSSHSourcesSQL,
		accountID, tenantID)
	if err != nil {
		return target, vmSnapshotSSHSource{}, netip.Addr{}, fmt.Errorf("SSH datasource lookup: %w", err)
	}
	source, ip, err := chooseVMSnapshotSSHSource(sources, addresses)
	if err != nil {
		return target, source, ip, vmSnapshotSkipError{vmSnapshotNoSourceReason(target.Name, addresses, err)}
	}
	return target, source, ip, nil
}

// vmSnapshotNoSourceReason says what to change so the VM gets a snapshot.
func vmSnapshotNoSourceReason(vm string, addresses []netip.Addr, err error) string {
	if errors.Is(err, errNoVMSnapshotSSHSource) {
		ips := make([]string, 0, len(addresses))
		for _, a := range addresses {
			ips = append(ips, a.String())
		}
		return fmt.Sprintf("no SSH login on this account's VM agent covers **%s** (%s). Add a login for this address, or include it in a login's allowed hosts, to get a snapshot on this VM's alerts.",
			vm, strings.Join(ips, ", "))
	}
	return fmt.Sprintf("%s. Remove one, or narrow its allowed hosts, so it is clear which login to use for **%s**.", strings.TrimSuffix(err.Error(), "."), vm)
}

// vmSnapshotIsWindows reads the inventory's OS: os_family from the VM agent,
// Platform from EC2, osType from Azure.
func vmSnapshotIsWindows(meta []byte) bool {
	var m map[string]any
	if json.Unmarshal(meta, &m) != nil {
		return false
	}
	for _, key := range []string{"os_family", "Platform", "platform", "osType", "os_type"} {
		if v, ok := m[key].(string); ok && strings.Contains(strings.ToLower(v), "windows") {
			return true
		}
	}
	return false
}

func vmSnapshotAddresses(target vmSnapshotVM) ([]netip.Addr, error) {
	if ip, ok := strings.CutPrefix(target.ResourceID, "vm-"); ok {
		if addr, err := netip.ParseAddr(ip); err == nil {
			return []netip.Addr{addr.Unmap()}, nil
		}
	}
	var meta map[string]any
	if err := json.Unmarshal(target.Meta, &meta); err != nil {
		return nil, errors.New("VM has no valid address metadata")
	}
	var addresses []netip.Addr
	for _, key := range []string{"PrivateIpAddress", "PublicIpAddress"} {
		if raw, ok := meta[key].(string); ok {
			if addr, err := netip.ParseAddr(raw); err == nil {
				addr = addr.Unmap()
				if len(addresses) == 0 || addresses[0] != addr {
					addresses = append(addresses, addr)
				}
			}
		}
	}
	if len(addresses) == 0 {
		return nil, errors.New("VM has no verified IP address")
	}
	return addresses, nil
}

// vmSnapshotSSHAllows: a dynamic login covers the addresses in its allowed
// hosts; a static login dials one fixed host, so it covers a VM only when that
// host is exactly the VM's address (a hostname is not resolved to check).
func vmSnapshotSSHAllows(labels []byte, ip netip.Addr) bool {
	var metadata struct {
		Mode         string   `json:"mode"`
		Host         string   `json:"host"`
		AllowedHosts []string `json:"allowed_hosts"`
	}
	if json.Unmarshal(labels, &metadata) != nil {
		return false
	}
	if metadata.Mode == "static" {
		addr, err := netip.ParseAddr(strings.TrimSpace(metadata.Host))
		return err == nil && addr.Unmap() == ip
	}
	if metadata.Mode != "dynamic" || len(metadata.AllowedHosts) == 0 {
		return false
	}
	for _, raw := range metadata.AllowedHosts {
		if addr, err := netip.ParseAddr(raw); err == nil && addr.Unmap() == ip {
			return true
		}
		if prefix, err := netip.ParsePrefix(raw); err == nil && prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// chooseVMSnapshotSSHSource prefers the first inventoried address with a unique
// eligible datasource. Ambiguity on that address is an error: trying the next
// address could use different credentials for the same VM.
func chooseVMSnapshotSSHSource(sources []vmSnapshotSSHSource, addresses []netip.Addr) (vmSnapshotSSHSource, netip.Addr, error) {
	for _, ip := range addresses {
		var eligible []vmSnapshotSSHSource
		for _, source := range sources {
			if source.Key != "" && vmSnapshotSSHAllows(source.Labels, ip) {
				eligible = append(eligible, source)
			}
		}
		if len(eligible) == 1 {
			return eligible[0], ip, nil
		}
		if len(eligible) > 1 {
			identities := make([]string, 0, len(eligible))
			for _, source := range eligible {
				identities = append(identities, source.Name+" ("+source.ID+")")
			}
			return vmSnapshotSSHSource{}, netip.Addr{}, fmt.Errorf("multiple SSH datasources cover this VM: %s", strings.Join(identities, ", "))
		}
	}
	return vmSnapshotSSHSource{}, netip.Addr{}, errNoVMSnapshotSSHSource
}

// ---- Account type cache -------------------------------------------------------

// vmAccountTypes caches cloud_accounts.account_type: CanAutoExecute runs for
// every event of every account, and the type of an account does not change.
var vmAccountTypes = &accountTypeCache{entries: map[string]accountTypeEntry{}}

type accountTypeCache struct {
	mu      sync.Mutex
	entries map[string]accountTypeEntry
}

type accountTypeEntry struct {
	vm      bool
	expires time.Time
}

func (c *accountTypeCache) isVM(tenantID, accountID string) bool {
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.entries[accountID]; ok && now.Before(e.expires) {
		c.mu.Unlock()
		return e.vm
	}
	c.mu.Unlock()

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false
	}
	var accountType string
	if err := dbms.Db.Get(&accountType, `SELECT COALESCE(account_type, '') FROM cloud_accounts WHERE id = $1 AND tenant = $2`, accountID, tenantID); err != nil {
		return false
	}
	vm := accountType == "vm"
	c.mu.Lock()
	c.entries[accountID] = accountTypeEntry{vm: vm, expires: now.Add(10 * time.Minute)}
	c.mu.Unlock()
	return vm
}

// ---- Cooldown and circuit breaker ---------------------------------------------

// vmSnapshotLimits is per replica: with several replicas a storm can still cost
// one login per replica per cooldown, which is the bound we accept.
var vmSnapshotLimits = newVMSnapshotLimiter()

type vmSnapshotLimiter struct {
	mu       sync.Mutex
	lastRun  map[string]vmSnapshotClaim  // cloud_resource_id -> last login claimed
	last     map[string]vmSnapshotRecent // cloud_resource_id -> last card (a snapshot or why there is none)
	held     map[string]vmSnapshotHold   // cloud_resource_id -> held off after the agent reported a failure
	tripped  map[string]vmSnapshotHold   // account_id -> breaker open after no answer
	cooldown time.Duration
	breaker  time.Duration
}

// vmSnapshotRecent is the last card for a VM: a snapshot, or a notice saying
// why there is none.
type vmSnapshotRecent struct {
	snap     vmSnapshot
	notice   string
	vm, host string
	captured time.Time
}

// vmSnapshotClaim is a login claimed for one event's snapshot of a VM.
type vmSnapshotClaim struct {
	at      time.Time
	eventID string
}

type vmSnapshotHold struct {
	until  time.Time
	notice string
}

func newVMSnapshotLimiter() *vmSnapshotLimiter {
	return &vmSnapshotLimiter{
		lastRun:  map[string]vmSnapshotClaim{},
		last:     map[string]vmSnapshotRecent{},
		held:     map[string]vmSnapshotHold{},
		tripped:  map[string]vmSnapshotHold{},
		cooldown: vmSnapshotCooldown,
		breaker:  vmSnapshotBreaker,
	}
}

// blocked returns why a login must not happen now, or "", without claiming.
func (l *vmSnapshotLimiter) blocked(accountID, resourceID string, now time.Time) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.blockedLocked(accountID, resourceID, now)
}

func (l *vmSnapshotLimiter) blockedLocked(accountID, resourceID string, now time.Time) string {
	if h, ok := l.tripped[accountID]; ok && now.Before(h.until) {
		return "account breaker open after an SSH failure"
	}
	if h, ok := l.held[resourceID]; ok && now.Before(h.until) {
		return "VM failed at the last attempt"
	}
	if last, ok := l.lastRun[resourceID]; ok && now.Sub(last.at) < l.cooldown {
		return "VM snapshotted within the cooldown"
	}
	return ""
}

// acquire returns why the alert gets no card, or "": after claiming the VM for
// a login, or when a recent card or a held-off notice can be shown without
// one. Check and claim share one lock, so concurrent alerts on one VM cannot
// all pass the check before any of them claims. The one alert left without a
// card is one arriving while another's login is still running.
func (l *vmSnapshotLimiter) acquire(accountID, resourceID, eventID string, now time.Time) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.recentLocked(resourceID, now); ok {
		return ""
	}
	if _, ok := l.heldNoticeLocked(accountID, resourceID, now); ok {
		return ""
	}
	if reason := l.blockedLocked(accountID, resourceID, now); reason != "" {
		return reason
	}
	l.claimLocked(resourceID, eventID, now)
	return ""
}

// next decides, under one lock, what AutoExecute shows: a recent card, the
// reason the VM or account is held off, or a login (run). A login needs this
// event's own claim, or a fresh one: time passes between CanAutoExecute and
// AutoExecute, and a reused card can expire in between, so a claim is never
// assumed.
func (l *vmSnapshotLimiter) next(accountID, resourceID, eventID string, now time.Time) (recent vmSnapshotRecent, notice string, run bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r, ok := l.recentLocked(resourceID, now); ok {
		return r, "", false
	}
	if n, ok := l.heldNoticeLocked(accountID, resourceID, now); ok {
		return vmSnapshotRecent{}, n, false
	}
	if c, ok := l.lastRun[resourceID]; ok && c.eventID == eventID && now.Sub(c.at) < l.cooldown {
		return vmSnapshotRecent{}, "", true
	}
	if l.blockedLocked(accountID, resourceID, now) != "" {
		return vmSnapshotRecent{}, "", false
	}
	l.claimLocked(resourceID, eventID, now)
	return vmSnapshotRecent{}, "", true
}

func (l *vmSnapshotLimiter) claimLocked(resourceID, eventID string, now time.Time) {
	l.lastRun[resourceID] = vmSnapshotClaim{at: now, eventID: eventID}
	l.pruneLocked(now)
}

// pruneLocked bounds the per-VM maps: expired entries mean nothing.
func (l *vmSnapshotLimiter) pruneLocked(now time.Time) {
	if len(l.lastRun)+len(l.last)+len(l.held) <= 5000 {
		return
	}
	for id, c := range l.lastRun {
		if now.Sub(c.at) >= l.cooldown {
			delete(l.lastRun, id)
		}
	}
	for id, r := range l.last {
		if now.Sub(r.captured) >= l.cooldown {
			delete(l.last, id)
		}
	}
	for id, h := range l.held {
		if !now.Before(h.until) {
			delete(l.held, id)
		}
	}
}

// recent returns the VM's last card if it is younger than the cooldown.
func (l *vmSnapshotLimiter) recent(resourceID string, now time.Time) (vmSnapshotRecent, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recentLocked(resourceID, now)
}

func (l *vmSnapshotLimiter) recentLocked(resourceID string, now time.Time) (vmSnapshotRecent, bool) {
	r, ok := l.last[resourceID]
	if !ok || now.Sub(r.captured) >= l.cooldown {
		return vmSnapshotRecent{}, false
	}
	return r, true
}

// heldNoticeLocked returns why the account or VM is held off, while it is.
func (l *vmSnapshotLimiter) heldNoticeLocked(accountID, resourceID string, now time.Time) (string, bool) {
	if h, ok := l.tripped[accountID]; ok && now.Before(h.until) {
		return h.notice, true
	}
	if h, ok := l.held[resourceID]; ok && now.Before(h.until) {
		return h.notice, true
	}
	return "", false
}

func (l *vmSnapshotLimiter) remember(resourceID string, r vmSnapshotRecent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.last[resourceID] = r
	l.pruneLocked(r.captured)
}

func (l *vmSnapshotLimiter) holdVM(resourceID string, now time.Time, notice string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held[resourceID] = vmSnapshotHold{until: now.Add(l.breaker), notice: notice}
}

func (l *vmSnapshotLimiter) trip(accountID string, now time.Time, notice string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tripped[accountID] = vmSnapshotHold{until: now.Add(l.breaker), notice: notice}
}

// ---- The alert the card is for ------------------------------------------------

// vmSnapshotAlert is what the card says about the alert itself: when it
// started, whether it had ended, and what it measured.
type vmSnapshotAlert struct {
	start     *time.Time
	ended     bool
	endedAt   *time.Time
	condition vmSnapshotCondition
}

// vmSnapshotCondition is what the alert measured, when that can be read from
// it: a host metric the snapshot also reads, and its threshold if the alert
// carries one, or a process it names.
type vmSnapshotCondition struct {
	metric    string // "memory", "cpu" or "disk"; "" when not one the snapshot reads
	op        string // ">=", ">", "<=" or "<"; "" when the alert gives no threshold
	threshold float64
	process   string
}

func vmSnapshotAlertFrom(ev playbooks.PlaybookEvent) vmSnapshotAlert {
	a := vmSnapshotAlert{start: ev.AlertStart(), condition: vmSnapshotConditionFrom(ev)}
	if strings.EqualFold(ev.Status, "resolved") || strings.EqualFold(ev.Status, "closed") {
		a.ended, a.endedAt = true, ev.EndedAt
	}
	return a
}

// vmSnapshotConditionExpr is a `condition` label like SolarWinds
// Observability's "system.memory.utilization.aggregated >= 40".
var vmSnapshotConditionExpr = regexp.MustCompile(`^\s*(.+?)\s*(>=|<=|>|<)\s*(-?[0-9]+(?:\.[0-9]+)?)\s*%?\s*$`)

// vmSnapshotProcessName finds the process a check names, in the two shapes
// Site24x7 uses: "Process nginx [Path -" and "'nginx' (PROCESS)". A looser
// "process <word>" would read "Process monitoring on host X" as a process.
var vmSnapshotProcessName = []*regexp.Regexp{
	regexp.MustCompile(`'([^'\s]+)'\s*\(process\)`),
	regexp.MustCompile(`\bprocess\s+([a-z0-9_.@+-]+)\s*\[path\b`),
}

func vmSnapshotConditionFrom(ev playbooks.PlaybookEvent) vmSnapshotCondition {
	var c vmSnapshotCondition
	texts := []string{ev.Name, ev.Labels["alertname"], ev.Labels["nb_alert_name"], ev.Labels["checks"]}
	if m := vmSnapshotConditionExpr.FindStringSubmatch(ev.Labels["condition"]); m != nil {
		if metric := vmSnapshotMetricClass(m[1]); metric != "" {
			if v, err := strconv.ParseFloat(m[3], 64); err == nil && v >= 0 && v <= 100 {
				c.metric, c.op, c.threshold = metric, m[2], v
			}
		}
	}
	for _, text := range texts {
		lower := strings.ToLower(text)
		for _, re := range vmSnapshotProcessName {
			if m := re.FindStringSubmatch(lower); m != nil {
				c.process = m[1]
				return c
			}
		}
	}
	return c
}

// vmSnapshotMetricClass maps an alert's metric to the snapshot reading it can
// be compared with: only a used share (utilization, usage, percent) of memory,
// CPU or disk space. Anything else (load average, bytes used, latency, disk
// I/O utilization, free space) maps to nothing rather than to the wrong number.
func vmSnapshotMetricClass(metric string) string {
	m := strings.ToLower(metric)
	share := false
	for _, s := range []string{"util", "usage", "percent", "pct"} {
		share = share || strings.Contains(m, s)
	}
	if !share {
		return ""
	}
	for _, other := range []string{"latency", "iops", "throughput", "free", "avail", "swap", "packet", "bytes", "load", "io.", ".io", "_io", "iowait", "wait", "steal", "read", "write", "queue", "inode"} {
		if strings.Contains(m, other) {
			return ""
		}
	}
	switch {
	case strings.Contains(m, "mem"):
		return "memory"
	case strings.Contains(m, "cpu") || strings.Contains(m, "processor"):
		return "cpu"
	case strings.Contains(m, "disk") || strings.Contains(m, "filesystem") || strings.Contains(m, "volume") || strings.Contains(m, "storage"):
		return "disk"
	}
	return ""
}

// ---- Output → card ------------------------------------------------------------

type vmSnapshot struct {
	uptime    string
	cores     int
	cpuBusy   float64 // percent busy over the one-second sample, when cpuBusyOK
	cpuBusyOK bool
	memory    string
	disk      string
	topMemory string
	topCPU    string
	errors    []string
	// errorsSource is journal, syslog, messages, or unreadable.
	errorsSource string
	oom          []string
	// oomSource is journal, kern.log, messages, or unreadable.
	oomSource string
	// newProcesses is the started-in-the-window table, header included; just
	// the header means none is still running.
	newProcesses string
	sar          string
	processes    map[string]bool
	// lookbackMin is the window the look-back sections cover.
	lookbackMin int
}

func (s vmSnapshot) empty() bool {
	return s.uptime == "" && s.memory == "" && s.disk == "" && s.topMemory == ""
}

var vmSnapshotMarker = regexp.MustCompile(`^==nb:([a-z_]+)==$`)

func parseVMSnapshot(stdout string) vmSnapshot {
	sections := map[string][]string{}
	current := ""
	for _, line := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		if m := vmSnapshotMarker.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			current = m[1]
			continue
		}
		if current != "" {
			sections[current] = append(sections[current], line)
		}
	}
	// Trim blank lines only: a table's first line keeps its leading spaces, or
	// its header no longer sits over its columns.
	block := func(name string) string {
		return strings.TrimRight(strings.Trim(strings.Join(sections[name], "\n"), "\n"), " \t\n")
	}
	// Log lines are redacted and capped to the last vmSnapshotErrorLines.
	logLines := func(name string) []string {
		var out []string
		for _, line := range sections[name] {
			if strings.TrimSpace(line) != "" {
				out = append(out, redactVMSnapshotLine(line))
			}
		}
		if len(out) > vmSnapshotErrorLines {
			out = out[len(out)-vmSnapshotErrorLines:]
		}
		return out
	}
	snap := vmSnapshot{
		uptime:       block("uptime"),
		memory:       block("memory"),
		disk:         block("disk"),
		topMemory:    block("top_memory"),
		topCPU:       block("top_cpu"),
		errors:       logLines("errors"),
		errorsSource: strings.TrimSpace(block("errors_source")),
		oom:          logLines("oom"),
		oomSource:    strings.TrimSpace(block("oom_source")),
		newProcesses: block("new_processes"),
		sar:          block("sar"),
	}
	snap.cores, _ = strconv.Atoi(strings.TrimSpace(block("cores")))
	snap.cpuBusy, snap.cpuBusyOK = cpuBusyPercent(sections["cpu_stat"])
	if names := sections["processes"]; len(names) > 0 {
		snap.processes = map[string]bool{}
		for _, name := range names {
			// Lower-cased: the alert's name is matched case-insensitively.
			if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
				snap.processes[name] = true
			}
		}
	}
	return snap
}

// cpuBusyPercent reads two /proc/stat "cpu" lines a second apart: busy is the
// share of that second not spent idle or waiting on I/O.
func cpuBusyPercent(lines []string) (float64, bool) {
	var samples [][]float64
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != "cpu" {
			continue
		}
		var values []float64
		// user nice system idle iowait irq softirq steal; guest time is already
		// counted in user.
		for _, f := range fields[1:min(len(fields), 9)] {
			v, err := strconv.ParseFloat(f, 64)
			if err != nil {
				return 0, false
			}
			values = append(values, v)
		}
		samples = append(samples, values)
	}
	if len(samples) != 2 || len(samples[0]) != len(samples[1]) {
		return 0, false
	}
	var total, idle float64
	for i := range samples[0] {
		d := samples[1][i] - samples[0][i]
		total += d
		if i == 3 || i == 4 {
			idle += d
		}
	}
	if total <= 0 {
		return 0, false
	}
	return (total - idle) / total * 100, true
}

var (
	vmSnapshotAuthHdr = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization)\s*[:=]\s*(?:(?:bearer|basic|token|digest)\s+)?\S+`)
	vmSnapshotCookie  = regexp.MustCompile(`(?i)\b(set-cookie|cookie)\s*:\s*.*$`)
	vmSnapshotBearer  = regexp.MustCompile(`(?i)\b(bearer)\s+\S+`)
	// A secret-looking key (with any prefix: DB_PASSWORD, client_secret,
	// "password" in JSON) followed by ':' or '='. The separator is required, so
	// prose like "Failed password for root" keeps its words.
	vmSnapshotSecretKV = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:password|passwd|pwd|secret|token|api[_-]?key|apikey|access[_-]?key|private[_-]?key|credentials?)[A-Za-z0-9_.-]*["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;&"']+)`)
	vmSnapshotURLCreds = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`)
	vmSnapshotAWSKey   = regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)
	vmSnapshotMySQLPw  = regexp.MustCompile(`(\b(?:mysql|mysqldump|mariadb)\b.*?\s-p)\S+`)
	vmSnapshotLongBlob = regexp.MustCompile(`[A-Za-z0-9+/_=-]{32,}`)
)

// redactVMSnapshotLine masks what commonly leaks into error lines (key=value
// secrets, auth headers, cookies, credentials in URLs, cloud keys, long tokens)
// and caps the length. Best effort: it narrows the exposure; it does not
// guarantee none.
func redactVMSnapshotLine(line string) string {
	line = vmSnapshotAuthHdr.ReplaceAllString(line, "$1: [redacted]")
	line = vmSnapshotCookie.ReplaceAllString(line, "$1: [redacted]")
	line = vmSnapshotBearer.ReplaceAllString(line, "$1 [redacted]")
	line = vmSnapshotSecretKV.ReplaceAllString(line, "$1[redacted]")
	line = vmSnapshotURLCreds.ReplaceAllString(line, "$1[redacted]@")
	line = vmSnapshotAWSKey.ReplaceAllString(line, "[redacted]")
	line = vmSnapshotMySQLPw.ReplaceAllString(line, "$1[redacted]")
	line = vmSnapshotLongBlob.ReplaceAllStringFunc(line, func(m string) string {
		if looksLikeToken(m) {
			return "[redacted]"
		}
		return m
	})
	line = strings.TrimRight(line, " \t")
	if len(line) > vmSnapshotLineChars {
		line = line[:vmSnapshotLineChars] + "…"
	}
	return line
}

// looksLikeToken separates a key or hash from a long name: a token mixes
// letters and digits and is not a path or a hyphenated name.
func looksLikeToken(s string) bool {
	if strings.Count(s, "/") >= 2 || strings.Count(s, "-") >= 3 {
		return false
	}
	return strings.ContainsAny(s, "0123456789") &&
		strings.ContainsAny(strings.ToLower(s), "abcdefghijklmnopqrstuvwxyz")
}

// memoryUsedPercent reads `free -m`: used is total minus available, which is
// what a reader means by "memory used" (buff/cache is reclaimable).
func memoryUsedPercent(free string) (float64, bool) {
	for _, line := range strings.Split(free, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 7 && fields[0] == "Mem:" {
			total, err1 := strconv.ParseFloat(fields[1], 64)
			available, err2 := strconv.ParseFloat(fields[6], 64)
			if err1 == nil && err2 == nil && total > 0 {
				return (total - available) / total * 100, true
			}
		}
	}
	return 0, false
}

// fullestDisk returns the mount with the highest Use% from `df -hP`.
func fullestDisk(df string) (string, int, bool) {
	mount, best, found := "", -1, false
	for _, line := range strings.Split(df, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || !strings.HasSuffix(fields[4], "%") {
			continue
		}
		pct, err := strconv.Atoi(strings.TrimSuffix(fields[4], "%"))
		if err != nil || vmSnapshotPseudoMount(fields[5]) {
			continue
		}
		if pct > best {
			mount, best, found = fields[5], pct, true
		}
	}
	return mount, best, found
}

// vmSnapshotPseudoMount is a kernel or boot filesystem: full or not, it is not
// where a host runs out of disk.
func vmSnapshotPseudoMount(mount string) bool {
	for _, prefix := range []string{"/sys", "/proc", "/dev", "/run", "/boot"} {
		if mount == prefix || strings.HasPrefix(mount, prefix+"/") {
			return true
		}
	}
	return false
}

var vmSnapshotLoad = regexp.MustCompile(`load averages?:\s*([0-9.]+)`)

func renderVMSnapshot(s vmSnapshot, vmName, host string, captured time.Time, alert vmSnapshotAlert) string {
	var b strings.Builder
	when := captured.UTC().Format("2006-01-02 15:04:05 UTC")
	if alert.start != nil && !alert.start.IsZero() {
		fmt.Fprintf(&b, "Captured **%s**, %s, on **%s** (%s).\n\n", when, vmSnapshotRelative(captured.Sub(*alert.start)), vmName, host)
	} else {
		fmt.Fprintf(&b, "Captured **%s** on **%s** (%s).\n\n", when, vmName, host)
	}
	if alert.ended {
		ended := "The alert had already ended"
		if alert.endedAt != nil && !alert.endedAt.IsZero() && !alert.endedAt.After(captured) {
			ended += " (at " + vmSnapshotClock(*alert.endedAt) + ")"
		}
		b.WriteString(ended + " when this was captured, so the readings below are from after it recovered. " +
			"The errors, out-of-memory kills and processes started cover the time of the alert.\n\n")
	}

	if now := vmSnapshotAlertNow(s, alert.condition); now != "" {
		b.WriteString("**" + now + "**\n\n")
	}
	if headline := vmSnapshotHeadline(s); headline != "" {
		b.WriteString(headline + "\n\n")
	}

	section := func(title, body string) {
		if body == "" {
			return
		}
		fmt.Fprintf(&b, "#### %s\n```\n%s\n```\n", title, strings.ReplaceAll(body, "```", "'''"))
	}
	note := func(title, body string) {
		fmt.Fprintf(&b, "#### %s\n%s\n", title, body)
	}
	window, started := "", "Processes started recently"
	if s.lookbackMin > 0 {
		window = fmt.Sprintf(" (last %d min)", s.lookbackMin)
		started = fmt.Sprintf("Processes started in the last %d min", s.lookbackMin)
	}

	section("Uptime and load", s.uptime)
	section("Memory (MiB)", s.memory)
	section("Disk", s.disk)
	section("Top processes by memory", s.topMemory)
	section("Top processes by CPU", s.topCPU)

	errorsTitle := "Recent system errors" + window
	switch {
	case len(s.errors) > 0 && (s.errorsSource == "syslog" || s.errorsSource == "messages"):
		section("Last lines of /var/log/"+s.errorsSource, strings.Join(s.errors, "\n"))
	case len(s.errors) > 0:
		section(errorsTitle, strings.Join(s.errors, "\n"))
	case s.errorsSource == "" || s.errorsSource == "unreadable":
		note(errorsTitle, "Not readable: there is no system journal or syslog the SSH user can read. Reading the journal needs root, or the adm or systemd-journal group.")
	default:
		note(errorsTitle, "None.")
	}

	oomTitle := "Out-of-memory kills" + window
	if s.oomSource == "kern.log" || s.oomSource == "messages" {
		oomTitle = "Out-of-memory kills (recent lines of /var/log/" + s.oomSource + ")"
	}
	switch {
	case len(s.oom) > 0:
		section(oomTitle, strings.Join(s.oom, "\n"))
	case s.oomSource == "unreadable":
		note(oomTitle, "Not readable: there is no kernel log the SSH user can read. Reading it needs root, or the adm or systemd-journal group.")
	case s.oomSource != "":
		note(oomTitle, "None.")
	}

	if s.newProcesses != "" {
		title := started + " (AGE_S is seconds since start)"
		if !strings.Contains(s.newProcesses, "\n") {
			note(title, "None still running.")
		} else {
			section(title, s.newProcesses)
		}
	}
	section("sar: CPU and memory history", s.sar)

	fmt.Fprintf(&b, "\n_Read-only snapshot taken over SSH. Log lines are redacted and capped at %d._\n", vmSnapshotErrorLines)
	return b.String()
}

// vmSnapshotAlertNow says whether what the alert measured is still the case:
// the same reading now against the alert's threshold, or whether the process it
// names is running.
func vmSnapshotAlertNow(s vmSnapshot, c vmSnapshotCondition) string {
	if c.process != "" && s.processes != nil {
		// ps truncates comm to 15 characters.
		name := c.process
		if len(name) > 15 {
			name = name[:15]
		}
		if s.processes[name] {
			return fmt.Sprintf("Process %s is running now.", c.process)
		}
		return fmt.Sprintf("Process %s is not running now.", c.process)
	}
	if c.op == "" {
		return ""
	}
	var reading string
	var value float64
	switch c.metric {
	case "memory":
		pct, ok := memoryUsedPercent(s.memory)
		if !ok {
			return ""
		}
		reading, value = fmt.Sprintf("Memory now %.0f%% used", pct), pct
	case "cpu":
		if !s.cpuBusyOK {
			return ""
		}
		reading, value = fmt.Sprintf("CPU now %.0f%% busy", s.cpuBusy), s.cpuBusy
	case "disk":
		mount, pct, ok := fullestDisk(s.disk)
		if !ok {
			return ""
		}
		reading, value = fmt.Sprintf("Fullest disk %s now at %d%%", mount, pct), float64(pct)
	default:
		return ""
	}
	limit := c.op + " " + strconv.FormatFloat(c.threshold, 'f', -1, 64)
	if vmSnapshotMeets(value, c.op, c.threshold) {
		return fmt.Sprintf("%s, still past the alert level (%s).", reading, limit)
	}
	return fmt.Sprintf("%s, within the alert level (%s).", reading, limit)
}

func vmSnapshotMeets(value float64, op string, threshold float64) bool {
	switch op {
	case ">=":
		return value >= threshold
	case ">":
		return value > threshold
	case "<=":
		return value <= threshold
	case "<":
		return value < threshold
	}
	return false
}

// vmSnapshotRelative says when the snapshot was taken against the alert's
// start: a reused snapshot can predate the alert it is shown on.
func vmSnapshotRelative(d time.Duration) string {
	dir := "after the alert started"
	if d <= -time.Second {
		d, dir = -d, "before this alert started"
	}
	if d < time.Minute {
		return fmt.Sprintf("%d s %s", int(d.Seconds()), dir)
	}
	return fmt.Sprintf("%d min %s", int(d.Minutes()), dir)
}

// vmSnapshotHeadline is the one line a reader needs before the detail.
func vmSnapshotHeadline(s vmSnapshot) string {
	var parts []string
	if pct, ok := memoryUsedPercent(s.memory); ok {
		parts = append(parts, fmt.Sprintf("Memory %.0f%% used", pct))
	}
	if s.cpuBusyOK {
		parts = append(parts, fmt.Sprintf("CPU %.0f%% busy", s.cpuBusy))
	}
	if mount, pct, ok := fullestDisk(s.disk); ok {
		parts = append(parts, fmt.Sprintf("Fullest disk %s at %d%%", mount, pct))
	}
	if m := vmSnapshotLoad.FindStringSubmatch(s.uptime); m != nil {
		if s.cores > 0 {
			parts = append(parts, fmt.Sprintf("Load %s on %d cores", m[1], s.cores))
		} else {
			parts = append(parts, "Load "+m[1])
		}
	}
	return strings.Join(parts, " · ")
}

// vmSnapshotCard is a markdown card. The fields match what the investigate
// page's TextEnricherDynamicCard reads (top-level `title`, markdown `data`),
// dispatched by actual_action_name "text_enricher" in
// app/src/pages/investigate.jsx; PlaybookActionResponseMarkdown would put the
// body in `text`, which that card cannot read. TestVMSnapshotCardShape pins it.
type vmSnapshotCard struct {
	Data           string                                    `json:"data"`
	Title          string                                    `json:"title"`
	AdditionalInfo map[string]any                            `json:"additional_info"`
	Insight        []playbooks.PlaybookActionResponseInsight `json:"insight"`
}

func (c vmSnapshotCard) GetFormatName() string             { return "markdown" }
func (c vmSnapshotCard) GetData() any                      { return c.Data }
func (c vmSnapshotCard) GetAdditionalInfo() map[string]any { return c.AdditionalInfo }
func (c vmSnapshotCard) GetInsights() []playbooks.PlaybookActionResponseInsight {
	return c.Insight
}

func newVMSnapshotCard(markdown string) vmSnapshotCard {
	return vmSnapshotCard{
		Data:  markdown,
		Title: vmSnapshotTitle,
		AdditionalInfo: map[string]any{
			"title":              vmSnapshotTitle,
			"action_name":        vmSnapshotActionName,
			"actual_action_name": "text_enricher",
		},
	}
}
