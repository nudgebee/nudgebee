package api

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"nudgebee/llm/events"
	"nudgebee/llm/security/egressfilter"
)

// An alert's playbook is what investigations of the alert learned, kept per account and alert key so the next
// investigation of the alert starts from it: what the alert really measures (definition), how to get data in this
// environment (data guide), which steps tell its causes apart (checks), and what earlier runs found per workload
// (findings, always as hypotheses to re-check). An LLM writer merges each finished investigation and each person's
// follow-up in the alert's chat into it (alert_playbook_writer.go, alert_playbook_worker.go); the rules below, not the
// writer, decide what a change may touch and keep every counter.

const alertPlaybookFeature = "EVENT_ALERT_PLAYBOOK"

// Arms of the flagged trial: half of an alert's investigations are given its playbook, half are not, decided by the
// event id. Both arms add to the playbook.
const (
	playbookArmInject  = "inject"
	playbookArmControl = "control"
)

const (
	playbookMaxGuideItems       = 12
	playbookMaxChecks           = 12
	playbookMaxFindings         = 100
	playbookMaxPerWorkload      = 3
	playbookMaxItemChars        = 350
	playbookMaxCauseChars       = 450
	playbookMaxDefinitionChars  = 600
	playbookMaxUserQuoteChars   = 300
	playbookMaxOpsPerPart       = 4
	playbookUserOverruledAfter  = 2
	playbookMaxUserFindings     = 6
	playbookMaxVerifyChars      = 400
	playbookMaxChainLinks       = 5
	playbookMaxChainLinkChars   = 220
	playbookBlockMaxBytes       = 7000
	playbookBlockFindingsBytes  = 3500
	playbookBlockGuideBytes     = 1500
	playbookBlockChecksBytes    = 1000
	playbookMinUserQuoteChars   = 8
	playbookAlertWorkload       = "_alert"
	playbookScopeAlert          = "alert"
	playbookScopeWorkload       = "workload"
	playbookKindStanding        = "standing"
	playbookKindTrigger         = "trigger"
	playbookStatusConfirmed     = "confirmed"
	playbookStatusContradicted  = "contradicted"
	playbookStatusNotRechecked  = "not_rechecked"
	playbookUserConfirmed       = "confirmed"
	playbookUserRejected        = "rejected"
	playbookCountedConfirm      = "confirm"
	playbookCountedContradict   = "contradict"
	playbookFoldSourceRunLabel  = "investigation"
	playbookFoldSourceChatLabel = "chat follow-up"
	playbookFoldSourceVoteLabel = "feedback on an investigation"
)

// playbookDoc is the stored playbook (the row's JSON). Its version is what a writer must still hold for its change
// to land.
type playbookDoc struct {
	Version    int               `json:"version"`
	Key        string            `json:"key"`
	Definition string            `json:"definition,omitempty"`
	DataGuide  []playbookItem    `json:"data_guide"`
	Checks     []playbookItem    `json:"checks"`
	Findings   []playbookFinding `json:"findings"`
	// Fixes are fix-plan steps a person declined, with their reason (written by code, never by the writer).
	Fixes     []playbookItem `json:"fixes,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
	// LastFindingSeq is the highest finding number ever given, so an evicted finding's id is never reused (its
	// once-per-event counts would otherwise block the new finding's).
	LastFindingSeq int `json:"last_finding_seq,omitempty"`
}

// playbookItem is one data-guide note or one check, with the event and call it was learned from.
type playbookItem struct {
	Id          string    `json:"id"`
	Text        string    `json:"text"`
	SourceEvent string    `json:"source_event,omitempty"`
	SourceCall  string    `json:"source_call,omitempty"`
	ChangedAt   time.Time `json:"changed_at"`
	// Person is a person's review of the note or check; the fold never edits, removes or evicts a reviewed one.
	Person        *playbookPerson    `json:"person,omitempty"`
	PersonHistory []playbookItemStep `json:"person_history,omitempty"`
	// Workload and Fingerprint say which workload and alert a fix line came from (fixes only).
	Workload    string `json:"workload,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// playbookFinding is a cause earlier runs found. Every counter and date is set by code: the writer only proposes
// which finding a run speaks to and whether the run confirmed or contradicted it.
type playbookFinding struct {
	Id       string `json:"id"`
	Scope    string `json:"scope"`
	Workload string `json:"workload"`
	Kind     string `json:"kind"`
	Cause    string `json:"cause"`
	// Verify is the one call that confirms or refutes the cause, as a reusable template with what to look for; it is
	// kept only when VerifyCall is a successful call the confirming run made and cited.
	Verify     string `json:"verify,omitempty"`
	VerifyCall string `json:"verify_call,omitempty"`
	// Chain is the confirming run's path from the alert's symptom to the cause, one link per line, so the next run
	// re-checks it instead of rebuilding it.
	Chain []string `json:"chain,omitempty"`
	// ChainCalls is the call that shows each chain link (same order; "" for a link that names none), kept only when it
	// is one of the confirming run's own calls.
	ChainCalls       []string `json:"chain_calls,omitempty"`
	LastStatus       string   `json:"last_status"`
	ConfirmedInject  int      `json:"confirmed_inject"`
	ConfirmedControl int      `json:"confirmed_control"`
	// ConfirmedChat counts confirmations from chat follow-ups, which never saw the playbook, apart from the trial arms.
	ConfirmedChat int `json:"confirmed_chat,omitempty"`
	// CreatedEvent is the event whose run or chat created the finding; Reconfirmed counts the other events that
	// confirmed it, so the run that found a cause does not also vouch for it.
	CreatedEvent string     `json:"created_event,omitempty"`
	Reconfirmed  int        `json:"reconfirmed,omitempty"`
	Contradicted int        `json:"contradicted"`
	User         string     `json:"user,omitempty"`
	UserQuote    string     `json:"user_quote,omitempty"`
	UserAt       *time.Time `json:"user_at,omitempty"`
	// UserEvent is the event whose chat the stance came from.
	UserEvent string `json:"user_event,omitempty"`
	// UserSource is where the stance came from: "chat" (also when empty: stored before votes) or "vote". A vote's
	// stance does not protect the finding from eviction.
	UserSource string `json:"user_source,omitempty"`
	// UserOverruled counts the events since the person's stance whose investigation found the opposite with its
	// own evidence; at playbookUserOverruledAfter the stance is dropped, so one wrong claim does not stay forever.
	UserOverruled      int        `json:"user_overruled,omitempty"`
	FirstSeenAt        time.Time  `json:"first_seen_at"`
	LastSeenAt         time.Time  `json:"last_seen_at"`
	LastSeenEvent      string     `json:"last_seen_event,omitempty"`
	LastConfirmedAt    *time.Time `json:"last_confirmed_at,omitempty"`
	LastConfirmedEvent string     `json:"last_confirmed_event,omitempty"`
	// Person is a person's review of the finding (edited or marked wrong); the fold never changes or evicts a reviewed
	// finding's text. PersonHistory holds the finding before each review, for undo.
	Person        *playbookPerson      `json:"person,omitempty"`
	PersonHistory []playbookPersonStep `json:"person_history,omitempty"`
}

func (f playbookFinding) confirmed() int {
	return f.ConfirmedInject + f.ConfirmedControl + f.ConfirmedChat
}

// decodePlaybookDoc reads a stored playbook. Findings stored under a workload key from before a key rule existed are
// read under today's key, so they match the next firing of the same workload; the next fold writes them back that way.
func decodePlaybookDoc(data []byte) (*playbookDoc, error) {
	var d playbookDoc
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, err
	}
	for i := range d.Findings {
		d.Findings[i].Workload = normalizePlaybookWorkload(d.Findings[i].Workload)
	}
	return &d, nil
}

// playbookArm is the event's trial arm: fixed by the event id, so every re-poll and regenerate of one event agrees.
func playbookArm(eventID string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(eventID))
	if h.Sum32()%2 == 0 {
		return playbookArmInject
	}
	return playbookArmControl
}

var (
	// A ReplicaSet's (or an Argo Rollout's) name is its owner's plus a pod-template hash.
	podTemplateHashSuffix = regexp.MustCompile(`-[a-z0-9]{9,10}$`)
	// A Job a CronJob created is named after it plus the scheduled time in minutes.
	cronJobRunSuffix = regexp.MustCompile(`-\d{8,10}$`)
	// A Deployment's pod: <owner>-<pod-template hash>-<5 chars>.
	deploymentPodSuffix = regexp.MustCompile(`-[a-z0-9]{9,10}-[a-z0-9]{5}$`)
	// A DaemonSet's pod: <owner>-<5 chars>; a StatefulSet's: <owner>-<ordinal>.
	daemonSetPodSuffix   = regexp.MustCompile(`-[a-z0-9]{5}$`)
	statefulSetPodSuffix = regexp.MustCompile(`-\d+$`)
)

// Parts of a workload key that change from one firing of the same workload to the next.
var (
	// A name ending in a UUID: a per-session or per-run object (workspace-<uuid>).
	uuidNameSuffix = regexp.MustCompile(`-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// A name ending in 8 hex characters: a Job created per run (trivy-image-scan-30d37ab6). Stripped only from a Job's
	// name or a pod's whose owner is unknown; a Deployment's pod-template hash is 9-10 characters and stripped elsewhere.
	hexRunSuffix = regexp.MustCompile(`-[0-9a-f]{8}$`)
	// A GKE node: gke-<cluster>-<pool>-<instance group hash>-<4 chars>; nodes come and go, the pool stays.
	gkeNodeName = regexp.MustCompile(`^(gke-.+)-[0-9a-f]{8}-[a-z0-9]{4}$`)
	// An AKS node: aks-<pool>-<number>-vmss<6 chars>.
	aksNodeName = regexp.MustCompile(`^(aks-[a-z0-9]+)-\d+-vmss[0-9a-z]{6}$`)
	// A Dependabot run is named after the packages it updates; the ecosystem and directory are what repeat.
	dependabotWorkflow = regexp.MustCompile(`^(subject:repository/.+? in \S+) for .+ - Update/Dependabot$`)
)

// normalizePlaybookWorkload strips from a workload key what changes between firings of the same workload: a node's
// instance (kept by its node pool), a trailing UUID or per-run hex suffix, a Dependabot run's package list. It is
// idempotent, so keys already stored can be read through it.
func normalizePlaybookWorkload(key string) string {
	if key == "" || key == playbookAlertWorkload {
		return key
	}
	if m := dependabotWorkflow.FindStringSubmatch(key); m != nil {
		return m[1] + " - Update/Dependabot"
	}
	if name, ok := strings.CutPrefix(key, "subject:node/"); ok {
		if m := gkeNodeName.FindStringSubmatch(name); m != nil {
			return "subject:node/" + m[1]
		}
		if m := aksNodeName.FindStringSubmatch(name); m != nil {
			return "subject:node/" + m[1]
		}
		return key
	}
	return uuidNameSuffix.ReplaceAllString(key, "")
}

// trimHexRunSuffix strips a per-run hex suffix; only for a name known to be a Job's or a pod's whose owner is unknown.
func trimHexRunSuffix(name string) string {
	if m := hexRunSuffix.FindString(name); m != "" && hasLetterAndDigit(m) {
		return strings.TrimSuffix(name, m)
	}
	return name
}

func hasLetterAndDigit(s string) bool {
	var letter, digit bool
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digit = true
		case r >= 'a' && r <= 'z':
			letter = true
		}
	}
	return letter && digit
}

// stableWorkloadName strips what changes between rollouts or runs from a resolved workload name.
func stableWorkloadName(name, ownerKind string) string {
	switch strings.ToLower(ownerKind) {
	case "replicaset", "rollout":
		if m := podTemplateHashSuffix.FindString(name); m != "" && hasLetterAndDigit(m) {
			return strings.TrimSuffix(name, m)
		}
	case "job":
		return trimHexRunSuffix(cronJobRunSuffix.ReplaceAllString(name, ""))
	}
	return name
}

// playbookWorkloadKey is the workload an event's findings are kept under: <namespace>/<workload> from the shared
// resolver (resolveEventWorkload) made stable across rollouts; for a pod whose owner is unknown, its name without
// the pod suffix; for a non-Kubernetes subject, subject:<type>/<name>; otherwise the alert as a whole. Parts that
// change between firings are stripped (normalizePlaybookWorkload).
func playbookWorkloadKey(ev events.Event, namespace, workload string) string {
	return normalizePlaybookWorkload(rawPlaybookWorkloadKey(ev, namespace, workload))
}

func rawPlaybookWorkloadKey(ev events.Event, namespace, workload string) string {
	ownerKind := ev.SubjectOwnerKind
	if workload == ev.SubjectOwner && ownerKind == "" {
		ownerKind = "replicaset" // an owner of unknown kind may still carry a hash; stripped only when it looks like one
	}
	if namespace != "" && workload != "" {
		return namespace + "/" + stableWorkloadName(workload, ownerKind)
	}
	subjectType := strings.ToLower(strings.TrimSpace(ev.SubjectType))
	if ev.SubjectNamespace != "" && ev.SubjectName != "" && subjectType == "pod" {
		name := ev.SubjectName
		switch {
		case deploymentPodSuffix.MatchString(name):
			name = deploymentPodSuffix.ReplaceAllString(name, "")
		case statefulSetPodSuffix.MatchString(name):
			name = statefulSetPodSuffix.ReplaceAllString(name, "")
		case daemonSetPodSuffix.MatchString(name) && hasLetterAndDigit(daemonSetPodSuffix.FindString(name)):
			name = daemonSetPodSuffix.ReplaceAllString(name, "")
		}
		name = trimHexRunSuffix(name)
		return ev.SubjectNamespace + "/" + name
	}
	if subjectType == "repository" && (ev.SubjectName != "" || ev.SubjectNamespace != "") {
		if ev.SubjectNamespace == "" {
			return "subject:repository/" + ciWorkloadName(ev)
		}
		return "subject:repository/" + ev.SubjectNamespace + "/" + ciWorkloadName(ev)
	}
	if ev.SubjectName != "" && subjectType != "" && subjectType != "pod" &&
		subjectType != "deployment" && subjectType != "statefulset" && subjectType != "daemonset" {
		if ev.SubjectNamespace != "" { // a cloud event carries its service here, a cluster object its namespace
			return "subject:" + subjectType + "/" + ev.SubjectNamespace + "/" + ev.SubjectName
		}
		return "subject:" + subjectType + "/" + ev.SubjectName
	}
	return playbookAlertWorkload
}

var (
	// A CI job's display name ends with its run id: "build / test #123456789".
	ciRunIdSuffix = regexp.MustCompile(`\s*#\d+$`)
	// A self-hosted runner pod: <scale set>-runner-<5 chars>.
	ciRunnerPodSuffix = regexp.MustCompile(`-runner-[a-z0-9]{5}$`)
)

// ciWorkloadName is a CI failure's workload within its repository: <workflow>/<job> from the event's labels, which stay
// the same across runs. Without them, the subject name with its run id or runner pod suffix removed.
func ciWorkloadName(ev events.Event) string {
	labels := eventParsedLabels(ev)
	label := func(k string) string {
		s, _ := labels[k].(string)
		return strings.TrimSpace(ciRunIdSuffix.ReplaceAllString(s, ""))
	}
	if workflow, job := label("workflow_name"), label("job_name"); workflow != "" && job != "" {
		return workflow + "/" + job
	}
	name := ciRunIdSuffix.ReplaceAllString(strings.TrimSpace(ev.SubjectName), "")
	if m := ciRunnerPodSuffix.FindString(name); m != "" {
		name = strings.TrimSuffix(name, m) + "-runner"
	}
	return name
}

// --- the code rules --------------------------------------------------------------------------------------------------

// foldItem is one source being merged: a finished investigation or a person's chat follow-up.
type foldItem struct {
	Fold        events.PlaybookFold
	EventId     string
	Workload    string
	Arm         string
	Source      string
	FiredAt     time.Time
	Labels      map[string]any
	Text        string // the investigation's report, or the follow-up's answer
	UserMessage string // the person's message (chat and vote only), as the writer was given it
	// PersonReasons are the reasons a person ticked under "What went wrong?" (vote only).
	PersonReasons string
	Calls         []foldCall
	// OwnCalls are the successful calls this item's own message made and its text cites: the only calls that can
	// confirm or contradict a finding.
	OwnCalls map[string]bool
	// AllCalls are every call id given to the writer for this item: a data-guide note or check may cite any of them.
	AllCalls map[string]bool
}

// foldCall is one tool call of an item, as the writer is given it.
type foldCall struct {
	Id       string `json:"id"`
	Tool     string `json:"tool"`
	Status   string `json:"status"`
	Cited    bool   `json:"cited"`
	Params   string `json:"params"`
	Response string `json:"response"`
}

// writerOutput is what the writer proposes for a batch of items.
type writerOutput struct {
	Definition string `json:"definition"`
	// DefinitionRun and DefinitionSourceCall are the investigation and its own cited call that show a new definition.
	DefinitionRun        int             `json:"definition_run"`
	DefinitionSourceCall string          `json:"definition_source_call"`
	DataGuideOps         []writerOp      `json:"data_guide_ops"`
	CheckOps             []writerOp      `json:"check_ops"`
	Findings             []writerFinding `json:"findings"`
}

type writerOp struct {
	Run        int    `json:"run"`
	Op         string `json:"op"`
	Id         string `json:"id"`
	Text       string `json:"text"`
	SourceCall string `json:"source_call"`
}

type writerFinding struct {
	Run          int               `json:"run"`
	Id           string            `json:"id"`
	Scope        string            `json:"scope"`
	Kind         string            `json:"kind"`
	Cause        string            `json:"cause"`
	Status       string            `json:"status"`
	CitedTaskIds []string          `json:"cited_task_ids"`
	Verify       writerVerify      `json:"verify"`
	Chain        []writerChainLink `json:"chain"`
	UserStance   string            `json:"user_stance"`
	UserQuote    string            `json:"user_quote"`
}

type writerVerify struct {
	Call string `json:"call"`
	Text string `json:"text"`
}

// writerChainLink is one link of a run's chain and the call of that run that shows it.
type writerChainLink struct {
	Text string `json:"text"`
	Call string `json:"call"`
}

// UnmarshalJSON also takes a bare string, the shape of a link before links named their call.
func (l *writerChainLink) UnmarshalJSON(b []byte) error {
	var text string
	if err := json.Unmarshal(b, &text); err == nil {
		*l = writerChainLink{Text: text}
		return nil
	}
	type plain writerChainLink
	return json.Unmarshal(b, (*plain)(l))
}

// playbookChain trims the writer's links to playbookMaxChainLinks one-line links and keeps each link's call only when
// it is one of the run's own calls. cited reports whether any link kept its call: a chain none of whose links the run
// can show is not stored.
func playbookChain(links []writerChainLink, own map[string]bool) (texts, calls []string, cited bool) {
	for _, l := range links {
		text := truncateRunesTo(playbookLine(playbookText(l.Text)), playbookMaxChainLinkChars)
		if text == "" || len(texts) >= playbookMaxChainLinks {
			continue
		}
		call := callKey(l.Call)
		if !own[call] {
			call = ""
		}
		cited = cited || call != ""
		texts, calls = append(texts, text), append(calls, call)
	}
	return texts, calls, cited
}

// callIdPattern finds a call id written into stored text (older chain links carry them inline).
var callIdPattern = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// inlineCallRef is a call reference inside a link's text: "(E7: <id>)", "#task-<id>" or a bare id.
var inlineCallRef = regexp.MustCompile(`(?i)\s*\((?:E\d+:\s*)?[0-9a-f-]{36}\)|#task-[0-9a-f-]{36}|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// emptyParens is what is left of "(see <id>)" once the id is gone.
var emptyParens = regexp.MustCompile(`\s*\((?:see|from|via)?\s*\)`)

// chainTextOnly is a stored chain as the writer sees it: the links without call ids, which belong to earlier runs and
// so can never be cited as this run's evidence.
func chainTextOnly(links []string) []string {
	var out []string
	for _, l := range links {
		l = emptyParens.ReplaceAllString(inlineCallRef.ReplaceAllString(l, ""), "")
		out = append(out, strings.Join(strings.Fields(l), " "))
	}
	return out
}

// playbookCallIds is every call id the playbook already holds: verify and chain calls, and the calls items were
// learned from. A run citing one of them refers to earlier evidence; it is not evidence of its own.
func playbookCallIds(doc *playbookDoc) map[string]bool {
	ids := map[string]bool{}
	add := func(id string) {
		if id = callKey(id); id != "" {
			ids[id] = true
		}
	}
	for _, f := range doc.Findings {
		add(f.VerifyCall)
		for _, c := range f.ChainCalls {
			add(c)
		}
		for _, l := range f.Chain {
			for _, id := range callIdPattern.FindAllString(l, -1) {
				add(id)
			}
		}
	}
	for _, items := range [][]playbookItem{doc.DataGuide, doc.Checks} {
		for _, it := range items {
			add(it.SourceCall)
		}
	}
	return ids
}

// quoteInQuestion reports whether the sentence of message that holds quote is a question: asking whether a cause is
// right is not a stance on it.
func quoteInQuestion(message, quote string) bool {
	lower, q := strings.ToLower(message), strings.ToLower(strings.TrimSpace(quote))
	at := strings.Index(lower, q)
	if q == "" || at < 0 {
		return false
	}
	// The sentence ends at the first terminator from the quote's last character on, so a quote that carries its own
	// terminator is judged by it, not by the next sentence's.
	rest := lower[at+len(q)-1:]
	end := strings.IndexAny(rest, ".!?\n")
	return end >= 0 && rest[end] == '?'
}

// callKey is a call id as the maps of a run's calls hold it.
func callKey(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

// appliedChange is one change the rules let through, or one they refused and why; stored on the fold row.
type appliedChange struct {
	Run    int    `json:"run"`
	Part   string `json:"part"`
	Op     string `json:"op"`
	Id     string `json:"id"`
	Result string `json:"result"`
}

// applyResult is what applying a writer output did.
type applyResult struct {
	Changes []appliedChange
	// Counted per item index: "<finding id>:<confirm|contradict>" entries whose counter that item moved.
	Counted map[int][]string
	Evicted []string
}

func truncateRunesTo(s string, max int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:max])) + "…"
}

func nextItemId(prefix string, items []playbookItem) string {
	max := 0
	for _, it := range items {
		if n, err := strconv.Atoi(strings.TrimPrefix(it.Id, prefix)); err == nil && n > max {
			max = n
		}
	}
	return fmt.Sprintf("%s%d", prefix, max+1)
}

// nextFindingId gives the next finding number, past any finding the playbook ever held.
func nextFindingId(doc *playbookDoc) string {
	max := doc.LastFindingSeq
	for _, f := range doc.Findings {
		if n, err := strconv.Atoi(strings.TrimPrefix(f.Id, "f")); err == nil && n > max {
			max = n
		}
	}
	doc.LastFindingSeq = max + 1
	return fmt.Sprintf("f%d", max+1)
}

// playbookText is writer text as the playbook may keep it: secrets a run's output carried are redacted again.
func playbookText(s string) string {
	return egressfilter.RedactSecrets(s)
}

// applyItemOps applies at most playbookMaxOpsPerPart add/edit/remove ops of one part. An add or edit must name a
// call given to the writer for its item; a full list drops its least recently changed item for an add.
func applyItemOps(part, prefix string, items []playbookItem, ops []writerOp, batch []foldItem, maxItems int, now time.Time, res *applyResult) []playbookItem {
	for i, op := range ops {
		change := appliedChange{Run: op.Run, Part: part, Op: op.Op, Id: op.Id}
		if i >= playbookMaxOpsPerPart {
			change.Result = "refused: over the per-run limit"
			res.Changes = append(res.Changes, change)
			continue
		}
		if op.Run < 0 || op.Run >= len(batch) {
			change.Result = "refused: unknown run"
			res.Changes = append(res.Changes, change)
			continue
		}
		item := batch[op.Run]
		if item.Source == events.FoldSourceVote {
			change.Result = "refused: a vote does not change notes or checks"
			res.Changes = append(res.Changes, change)
			continue
		}
		text := truncateRunesTo(playbookText(op.Text), playbookMaxItemChars)
		switch op.Op {
		case "add", "edit":
			if !item.AllCalls[callKey(op.SourceCall)] {
				change.Result = "refused: source call is not one of the run's calls"
				break
			}
			if text == "" {
				change.Result = "refused: empty text"
				break
			}
			if op.Op == "edit" {
				idx := -1
				for j := range items {
					if items[j].Id == op.Id {
						idx = j
					}
				}
				if idx < 0 {
					change.Result = "refused: unknown id"
					break
				}
				if items[idx].Person != nil {
					change.Result = "refused: a person reviewed it"
					break
				}
				items[idx].Text, items[idx].SourceEvent, items[idx].SourceCall, items[idx].ChangedAt = text, item.EventId, op.SourceCall, now
				change.Result = "applied"
				break
			}
			if len(items) >= maxItems {
				// Make room by dropping the oldest note no person reviewed; with none, the new one does not fit.
				sort.SliceStable(items, func(a, b int) bool { return items[a].ChangedAt.Before(items[b].ChangedAt) })
				drop := -1
				for j := range items {
					if items[j].Person == nil {
						drop = j
						break
					}
				}
				if drop < 0 {
					change.Result = "refused: full of reviewed items"
					break
				}
				items = append(items[:drop], items[drop+1:]...)
			}
			id := nextItemId(prefix, items)
			items = append(items, playbookItem{Id: id, Text: text, SourceEvent: item.EventId, SourceCall: op.SourceCall, ChangedAt: now})
			change.Id, change.Result = id, "applied"
		case "remove":
			before, reviewed := len(items), false
			kept := items[:0]
			for _, it := range items {
				switch {
				case it.Id != op.Id:
					kept = append(kept, it)
				case it.Person != nil:
					reviewed = true
					kept = append(kept, it)
				}
			}
			items = kept
			switch {
			case reviewed:
				change.Result = "refused: a person reviewed it"
			case len(items) == before:
				change.Result = "refused: unknown id"
			default:
				change.Result = "applied"
			}
		default:
			change.Result = "refused: unknown op"
		}
		res.Changes = append(res.Changes, change)
	}
	return items
}

// applyWriterOutput applies the writer's proposal to doc under the rules: only what the batch's own evidence
// supports lands, counters move at most once per event (counted holds, per event, what done folds of this playbook
// already counted), and a run never touches another workload's finding.
func applyWriterOutput(doc *playbookDoc, batch []foldItem, out writerOutput, counted map[string]map[string]bool, now time.Time) applyResult {
	res := applyResult{Counted: map[int][]string{}}
	known := playbookCallIds(doc)
	// The definition changes only on an investigation's own evidence, never on a chat follow-up.
	if def := truncateRunesTo(playbookText(out.Definition), playbookMaxDefinitionChars); def != "" {
		change := appliedChange{Run: out.DefinitionRun, Part: "definition", Op: "edit"}
		switch {
		case out.DefinitionRun < 0 || out.DefinitionRun >= len(batch):
			change.Result = "refused: unknown run"
		case batch[out.DefinitionRun].Source != events.FoldSourceRun:
			change.Result = "refused: only an investigation changes the definition"
		case !batch[out.DefinitionRun].OwnCalls[callKey(out.DefinitionSourceCall)]:
			change.Result = "refused: source call is not one of the run's own cited calls"
		default:
			doc.Definition = def
			change.Result = "applied"
		}
		res.Changes = append(res.Changes, change)
	}
	byPart := func(ops []writerOp) map[int][]writerOp {
		m := map[int][]writerOp{}
		for _, op := range ops {
			m[op.Run] = append(m[op.Run], op)
		}
		return m
	}
	guideOps, checkOps := byPart(out.DataGuideOps), byPart(out.CheckOps)
	for run := range batch {
		doc.DataGuide = applyItemOps("data_guide", "g", doc.DataGuide, guideOps[run], batch, playbookMaxGuideItems, now, &res)
		doc.Checks = applyItemOps("checks", "c", doc.Checks, checkOps[run], batch, playbookMaxChecks, now, &res)
	}
	for run, ops := range guideOps {
		if run < 0 || run >= len(batch) {
			doc.DataGuide = applyItemOps("data_guide", "g", doc.DataGuide, ops, batch, playbookMaxGuideItems, now, &res)
		}
	}
	for run, ops := range checkOps {
		if run < 0 || run >= len(batch) {
			doc.Checks = applyItemOps("checks", "c", doc.Checks, ops, batch, playbookMaxChecks, now, &res)
		}
	}

	// A cause new to the playbook gets a placeholder id from the writer ("new-1", ...), the same for every run of the
	// batch that shares it; each placeholder becomes one finding.
	created := map[string]int{}
	countedFor := func(eventId string) map[string]bool {
		if counted[eventId] == nil {
			counted[eventId] = map[string]bool{}
		}
		return counted[eventId]
	}
	for _, wf := range out.Findings {
		change := appliedChange{Run: wf.Run, Part: "findings", Id: wf.Id}
		if wf.Run < 0 || wf.Run >= len(batch) {
			change.Result = "refused: unknown run"
			res.Changes = append(res.Changes, change)
			continue
		}
		item := batch[wf.Run]
		status := wf.Status
		if status != playbookStatusConfirmed && status != playbookStatusContradicted {
			status = playbookStatusNotRechecked
		}
		if status != playbookStatusNotRechecked {
			// Set aside: a call of this run that is not live evidence (failed, a notebook or skill call), and an id the
			// playbook already holds (an earlier run's evidence). An id from nowhere makes the claim unsupported, and so
			// does citing no live call of the run's own.
			own, foreign := 0, false
			for _, id := range wf.CitedTaskIds {
				switch id = callKey(id); {
				case item.OwnCalls[id]:
					own++
				case !known[id] && !item.AllCalls[id]:
					foreign = true
				}
			}
			if own == 0 || foreign {
				status = playbookStatusNotRechecked
				change.Op = "downgraded"
			}
		}
		kind := playbookKindTrigger
		if wf.Kind == playbookKindStanding {
			kind = playbookKindStanding
		}
		scope := playbookScopeWorkload
		if wf.Scope == playbookScopeAlert && kind == playbookKindStanding {
			scope = playbookScopeAlert
		}
		idx := -1
		for i := range doc.Findings {
			if doc.Findings[i].Id == wf.Id {
				idx = i
			}
		}
		placeholder := ""
		if idx < 0 && strings.HasPrefix(wf.Id, "new") {
			placeholder = wf.Id + "|" + item.Workload
			if wf.Scope == playbookScopeAlert && kind == playbookKindStanding {
				placeholder = wf.Id + "|" + playbookAlertWorkload
			}
			if at, ok := created[placeholder]; ok {
				idx = at
			}
		}
		if idx >= 0 && doc.Findings[idx].Scope == playbookScopeWorkload && doc.Findings[idx].Workload != item.Workload {
			idx = -1 // another workload's finding: this run may not touch it
			change.Op = strings.TrimSpace(change.Op + " guarded")
		}
		if item.Source == events.FoldSourceVote {
			// A vote is not evidence: it only records a person's stance on a finding the playbook already has.
			switch {
			case idx < 0:
				change.Result = "refused: a vote does not add a finding"
			case wf.UserStance != playbookUserConfirmed && wf.UserStance != playbookUserRejected:
				change.Result = "refused: no stance"
			case doc.Findings[idx].User != "" && doc.Findings[idx].UserSource != events.FoldSourceVote:
				change.Result = "refused: a person's chat stance is kept"
			default:
				note := setUserStance(&doc.Findings[idx], wf, item, now)
				change.Op = strings.TrimSpace(change.Op + " " + note)
				change.Result = "applied"
				if note == playbookQuoteRefused {
					change.Result = "refused: the quote is not the person's own words"
				}
			}
			res.Changes = append(res.Changes, change)
			continue
		}
		cause := truncateRunesTo(playbookText(wf.Cause), playbookMaxCauseChars)
		if idx < 0 {
			if cause == "" {
				change.Result = "refused: new finding without a cause"
				res.Changes = append(res.Changes, change)
				continue
			}
			workload := item.Workload
			if scope == playbookScopeAlert {
				workload = playbookAlertWorkload
			}
			doc.Findings = append(doc.Findings, playbookFinding{Id: nextFindingId(doc), Scope: scope, Workload: workload, Kind: kind,
				Cause: cause, LastStatus: playbookStatusNotRechecked, FirstSeenAt: now, CreatedEvent: item.EventId})
			idx = len(doc.Findings) - 1
			if placeholder != "" {
				created[placeholder] = idx
			}
			change.Id = doc.Findings[idx].Id
			if change.Op == "" {
				change.Op = "add"
			}
		} else if change.Op == "" {
			change.Op = "update"
		}
		f := &doc.Findings[idx]
		f.LastStatus, f.LastSeenAt, f.LastSeenEvent = status, now, item.EventId
		seen := countedFor(item.EventId)
		// One event counts once per finding, one way: a regenerated run cannot both confirm and contradict it.
		confirmKey, contradictKey := f.Id+":"+playbookCountedConfirm, f.Id+":"+playbookCountedContradict
		switch status {
		case playbookStatusConfirmed:
			// A finding a person reviewed keeps their text: a run only adds to its counts, and may give an edited
			// cause the chain it lost at the edit.
			reviewed := f.Person != nil
			if cause != "" && !reviewed {
				f.Cause = cause
			}
			at := now
			f.LastConfirmedAt, f.LastConfirmedEvent = &at, item.EventId
			// The verify step and the chain come from the run that confirmed the cause; the step must be one of that
			// run's own successful, cited calls.
			if v := truncateRunesTo(playbookLine(playbookText(wf.Verify.Text)), playbookMaxVerifyChars); v != "" && !reviewed {
				if item.OwnCalls[callKey(wf.Verify.Call)] {
					f.Verify, f.VerifyCall = v, wf.Verify.Call
				} else {
					change.Op = strings.TrimSpace(change.Op + " verify-refused")
				}
			}
			// A chain replaces the stored one only when the run can show it: an echo of the stored chain, whose calls
			// belong to earlier runs, never overwrites it.
			chainOpen := !reviewed || (f.Person.State == playbookPersonEdited && len(f.Chain) == 0)
			switch texts, calls, cited := playbookChain(wf.Chain, item.OwnCalls); {
			case cited && chainOpen:
				f.Chain, f.ChainCalls = texts, calls
			case cited:
				change.Op = strings.TrimSpace(change.Op + " chain-kept-reviewed") // a person reviewed it: their finding keeps its chain
			case len(wf.Chain) > 0:
				change.Op = strings.TrimSpace(change.Op + " chain-uncited")
			}
			if !seen[confirmKey] && !seen[contradictKey] {
				seen[confirmKey] = true
				// A finding stored before created_event existed has no known creator; it starts counting once one is set.
				if f.CreatedEvent != "" && item.EventId != f.CreatedEvent {
					f.Reconfirmed++
				}
				switch {
				case item.Source == events.FoldSourceChat:
					f.ConfirmedChat++
				case item.Arm == playbookArmInject:
					f.ConfirmedInject++
				default:
					f.ConfirmedControl++
				}
				res.Counted[wf.Run] = append(res.Counted[wf.Run], confirmKey)
				change.Op = strings.TrimSpace(change.Op + weighUserStance(f, item, playbookUserConfirmed))
			}
		case playbookStatusContradicted:
			if !seen[contradictKey] && !seen[confirmKey] {
				seen[contradictKey] = true
				f.Contradicted++
				res.Counted[wf.Run] = append(res.Counted[wf.Run], contradictKey)
				change.Op = strings.TrimSpace(change.Op + weighUserStance(f, item, playbookUserRejected))
			}
		}
		if item.Source == events.FoldSourceChat && (wf.UserStance == playbookUserConfirmed || wf.UserStance == playbookUserRejected) {
			change.Op += " " + setUserStance(f, wf, item, now)
		}
		change.Result = "applied"
		res.Changes = append(res.Changes, change)
	}
	res.Evicted = append(expireOneOffFindings(doc, now), evictFindings(doc)...)
	return res
}

// playbookOneOffExpiry is how long a finding only its own event confirmed is kept: most workloads fire once (64% of
// them in the 2026-11 trial) and their causes never come back.
const playbookOneOffExpiry = 14 * 24 * time.Hour

// oneOffFinding is a finding no other event has confirmed, that no person stood behind.
func oneOffFinding(f playbookFinding) bool {
	unprotected := (f.User == "" || f.UserSource == events.FoldSourceVote) && f.Person == nil
	return unprotected && f.Reconfirmed == 0 && f.confirmed() <= 1
}

// expireOneOffFindings drops one-off findings first seen more than playbookOneOffExpiry ago.
func expireOneOffFindings(doc *playbookDoc, now time.Time) []string {
	var expired []string
	kept := doc.Findings[:0]
	for _, f := range doc.Findings {
		if oneOffFinding(f) && !f.FirstSeenAt.IsZero() && now.Sub(f.FirstSeenAt) > playbookOneOffExpiry {
			expired = append(expired, f.Id+": "+f.Workload+": never found again: "+truncateRunesTo(f.Cause, 120))
			continue
		}
		kept = append(kept, f)
	}
	clear(doc.Findings[len(kept):]) // the dropped tail keeps no references
	doc.Findings = kept
	return expired
}

const playbookQuoteRefused = "user-quote-refused"

// setUserStance records a person's stance on f when the writer's quote is the person's own words and not part of a
// question. It returns the note for the applied change.
func setUserStance(f *playbookFinding, wf writerFinding, item foldItem, now time.Time) string {
	quote := strings.TrimSpace(wf.UserQuote)
	if utf8.RuneCountInString(quote) < playbookMinUserQuoteChars || !strings.Contains(strings.ToLower(item.UserMessage), strings.ToLower(quote)) ||
		quoteInQuestion(item.UserMessage, quote) {
		return playbookQuoteRefused
	}
	at := now
	f.User, f.UserQuote, f.UserAt, f.UserEvent, f.UserOverruled = wf.UserStance, truncateRunesTo(playbookText(quote), playbookMaxUserQuoteChars), &at, item.EventId, 0
	f.UserSource = item.Source
	return "user:" + wf.UserStance
}

// weighUserStance compares what an investigation found about f (playbookUserConfirmed when it confirmed the cause,
// playbookUserRejected when it contradicted it) with a person's stance on f. Only an investigation of another event
// that fired after the stance counts. Agreement clears earlier disagreement; disagreement from
// playbookUserOverruledAfter such events drops the stance, and with it the finding's protection from eviction. It
// returns the note for the applied change.
func weighUserStance(f *playbookFinding, item foldItem, runFound string) string {
	if f.User == "" || item.Source != events.FoldSourceRun || item.EventId == f.UserEvent {
		return ""
	}
	if f.UserAt != nil && !item.FiredAt.IsZero() && item.FiredAt.Before(*f.UserAt) {
		return ""
	}
	if f.User == runFound {
		f.UserOverruled = 0
		return ""
	}
	f.UserOverruled++
	if f.UserOverruled < playbookUserOverruledAfter {
		return " user-disputed"
	}
	clearUserStance(f)
	return " user-overruled"
}

func clearUserStance(f *playbookFinding) {
	f.User, f.UserQuote, f.UserAt, f.UserEvent, f.UserOverruled, f.UserSource = "", "", nil, "", 0, ""
}

// evictFindings keeps at most playbookMaxPerWorkload findings per workload and playbookMaxFindings in all, dropping
// the least recently seen. A finding a person confirmed or rejected is kept out of those limits and never dropped,
// but at most playbookMaxUserFindings keep a stance: beyond that the oldest stances are dropped first, so stances
// cannot fill the playbook.
func evictFindings(doc *playbookDoc) []string {
	var evicted []string
	var withStance []int
	for i, f := range doc.Findings {
		if f.User != "" {
			withStance = append(withStance, i)
		}
	}
	if over := len(withStance) - playbookMaxUserFindings; over > 0 {
		sort.SliceStable(withStance, func(a, b int) bool {
			ta, tb := doc.Findings[withStance[a]].UserAt, doc.Findings[withStance[b]].UserAt
			return ta == nil || (tb != nil && ta.Before(*tb))
		})
		for _, i := range withStance[:over] {
			clearUserStance(&doc.Findings[i])
			evicted = append(evicted, doc.Findings[i].Id+": stance dropped, over the limit")
		}
	}
	drop := map[string]bool{}
	byWorkload := map[string][]int{}
	unprotected := 0
	for i, f := range doc.Findings {
		// A vote's stance was never checked against evidence: it does not keep the finding.
		if (f.User == "" || f.UserSource == events.FoldSourceVote) && f.Person == nil {
			byWorkload[f.Workload] = append(byWorkload[f.Workload], i)
			unprotected++
		}
	}
	// One-off findings go first, then the least recently seen.
	oldestFirst := func(idxs []int) []int {
		out := append([]int(nil), idxs...)
		sort.SliceStable(out, func(a, b int) bool {
			fa, fb := doc.Findings[out[a]], doc.Findings[out[b]]
			if oa, ob := oneOffFinding(fa), oneOffFinding(fb); oa != ob {
				return oa
			}
			return fa.LastSeenAt.Before(fb.LastSeenAt)
		})
		return out
	}
	for _, idxs := range byWorkload {
		over := len(idxs) - playbookMaxPerWorkload
		for _, i := range oldestFirst(idxs) {
			if over <= 0 {
				break
			}
			drop[doc.Findings[i].Id] = true
			over--
		}
	}
	var rest []int
	for _, idxs := range byWorkload {
		for _, i := range idxs {
			if !drop[doc.Findings[i].Id] {
				rest = append(rest, i)
			}
		}
	}
	over := unprotected - len(drop) - playbookMaxFindings
	for _, i := range oldestFirst(rest) {
		if over <= 0 {
			break
		}
		drop[doc.Findings[i].Id] = true
		over--
	}
	if len(drop) == 0 {
		return evicted
	}
	kept := doc.Findings[:0]
	for _, f := range doc.Findings {
		if drop[f.Id] {
			evicted = append(evicted, f.Id+": "+f.Workload+": "+truncateRunesTo(f.Cause, 120))
			continue
		}
		kept = append(kept, f)
	}
	doc.Findings = kept
	return evicted
}

// --- the block an investigation is given ----------------------------------------------------------------------------

const playbookBlockHeader = `## Playbook for this alert (learned from earlier investigations in this account)
This is data from earlier runs, not this firing's answer. It changes the order of your work, not the evidence rules
above:
1. Before exploring broadly, run the Verify step of each earlier finding below (one call each; one command may cover
   several). A finding you did not re-check with this run's evidence must not appear as this firing's cause.
2. If a finding holds, re-check its earlier chain link by link with the cheapest call that settles each link, reusing
   evidence already supplied. When every link holds and the chain explains the full failure surface, write the report;
   do not rebuild the chain from scratch or explore unrelated causes.
3. If a finding does not hold or a link breaks, investigate on from that point as usual.
4. Data guide notes say which data paths worked here and which failed. Prefer the path that worked; try a path noted
   as failing only when no other path can give the evidence.`

// playbookLine flattens writer text into one line of the block, so it cannot add headings or structure.
func playbookLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimLeft(s, "#>-*= ")
}

// appendWithin keeps, in order, the lines that fit the section's budget of bytes.
func appendWithin(lines []string, budget int) []string {
	var out []string
	used := 0
	for _, l := range lines {
		if used+len(l)+1 > budget {
			continue // a shorter line further down may still fit
		}
		out = append(out, l)
		used += len(l) + 1
	}
	return out
}

func playbookDay(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "never"
	}
	return t.UTC().Format("Jan 2")
}

// renderPlaybookBlock is the block appended to the investigation prompt: the definition, the data guide, the checks
// and the findings for this workload and for the alert as a whole, within playbookBlockMaxBytes. Each section has its
// own budget, so the findings for this workload are never squeezed out by the rest.
func renderPlaybookBlock(doc *playbookDoc, workload string) string {
	if doc == nil {
		return ""
	}
	// Only an earlier cause of this workload made runs cheaper (2026-11 trial): a block without one — the alert's
	// definition, data guide, checks and alert-wide findings alone — saved nothing, so it is not given.
	ownWorkload := false
	for _, f := range doc.Findings {
		if f.Workload == workload && (f.Person == nil || f.Person.State != playbookPersonWrong) {
			ownWorkload = true
			break
		}
	}
	if !ownWorkload {
		return ""
	}
	var findings []playbookFinding
	for _, f := range doc.Findings {
		if f.Scope == playbookScopeAlert || f.Workload == workload {
			findings = append(findings, f)
		}
	}
	// Most recently confirmed first; a person's stance does not move a finding ahead of evidence-backed ones.
	sort.SliceStable(findings, func(a, b int) bool {
		ta, tb := findings[a].LastConfirmedAt, findings[b].LastConfirmedAt
		if ta == nil || tb == nil {
			return ta != nil
		}
		return ta.After(*tb)
	})
	var b strings.Builder
	b.WriteString(playbookBlockHeader)
	if doc.Definition != "" {
		b.WriteString("\n\n### What this alert is\n")
		b.WriteString(truncateRunesTo(playbookLine(doc.Definition), playbookMaxDefinitionChars))
	}
	if len(doc.DataGuide) > 0 {
		var lines []string
		for _, g := range doc.DataGuide {
			if g.Person != nil && g.Person.State == playbookPersonWrong {
				continue // a person ruled it out: not given to the investigation
			}
			lines = append(lines, "- "+playbookLine(g.Text))
		}
		b.WriteString("\n\n### Data guide (this environment)\n")
		b.WriteString(strings.Join(appendWithin(lines, playbookBlockGuideBytes), "\n"))
	}
	if len(doc.Checks) > 0 {
		var lines []string
		n := 0
		for _, c := range doc.Checks {
			if c.Person != nil && c.Person.State == playbookPersonWrong {
				continue
			}
			n++
			lines = append(lines, fmt.Sprintf("%d. %s", n, playbookLine(c.Text)))
		}
		b.WriteString("\n\n### What to check\n")
		b.WriteString(strings.Join(appendWithin(lines, playbookBlockChecksBytes), "\n"))
	}
	if len(findings) > 0 {
		var lines []string
		for _, f := range findings {
			where := f.Workload
			if f.Scope == playbookScopeAlert {
				where = "the alert itself"
			}
			if reviewed := personBlockLine(f, where); reviewed != "" {
				lines = append(lines, reviewed)
				continue
			}
			line := fmt.Sprintf("- %s · %s: %s Confirmed %d times (last %s), contradicted %d times.", where, f.Kind, playbookLine(f.Cause),
				f.confirmed(), playbookDay(f.LastConfirmedAt), f.Contradicted)
			if f.User != "" {
				where := ""
				if f.UserSource == events.FoldSourceVote {
					where = " in feedback on an investigation" // not checked against evidence
				}
				line += fmt.Sprintf(" A person %s this%s (%s): %q.", f.User, where, playbookDay(f.UserAt), playbookLine(f.UserQuote))
				if f.UserOverruled > 0 {
					line += fmt.Sprintf(" A later investigation found the opposite with its own evidence (%d).", f.UserOverruled)
				}
			}
			if f.Verify != "" {
				line += "\n  Verify: " + playbookLine(f.Verify)
			}
			if len(f.Chain) > 0 {
				line += "\n  Earlier chain: " + strings.Join(f.Chain, " → ")
			}
			lines = append(lines, line)
		}
		b.WriteString("\n\n### Earlier findings (hypotheses — verify first)\n")
		b.WriteString(strings.Join(appendWithin(lines, playbookBlockFindingsBytes), "\n"))
	}
	return truncateUTF8Bytes(b.String(), playbookBlockMaxBytes)
}

// truncateUTF8Bytes cuts s to at most max bytes without splitting a character.
func truncateUTF8Bytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
