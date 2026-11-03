package tools

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
)

func init() {
	core.RegisterNBToolFactory(ToolSpendTags, func(accountId string) (core.NBTool, error) {
		return SpendTagsTool{}, nil
	})
}

const ToolSpendTags = "spend_tags"

const (
	spendTagsModeKeys  = "keys"
	spendTagsModeSplit = "split"
	spendTagsModeValue = "value"

	// spendTagsTopKeys is how many keys the keys mode lists; key_count says how many there are.
	spendTagsTopKeys = 25
	// spendTagsTopResources is how many resources the value mode lists.
	spendTagsTopResources = 10
	// The service split of one value is read by this key, which every bill line carries.
	spendTagsServiceKey = "nb_service_name"
)

// SpendTagsTool answers the FinOps tab's Tags view: how much of the cloud bill
// each tag key covers, one key's split by value, and one value's accounts,
// services and resources, from the spend_tag_*_v2 tables the view reads. The
// bill a key is measured against comes from the server (the accounts on the
// clouds that carry the key), so the tool only sums rows. Read-only.
type SpendTagsTool struct{}

func (t SpendTagsTool) Name() string             { return ToolSpendTags }
func (t SpendTagsTool) GetType() core.NBToolType { return core.NBToolTypeTool }

func (t SpendTagsTool) Description() string {
	return "The cloud bill by tag for a calendar month, the same figures as the FinOps tab's Tags view. " +
		"mode=keys: each tag key's coverage per billing currency (tagged spend against the bill of the clouds that carry it), and the clouds it leaves out. " +
		"mode=split with tag_key: that key's values, the rest of its values, the spend without it by service and by account, and the spend no tag can sit on. " +
		"mode=value with tag_key and tag_value: one value's accounts, services and top resources. " +
		"filters narrows every figure to bill lines carrying each key = value. Kubernetes clusters are left out."
}

func (t SpendTagsTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"mode": {
				Type:        core.ToolSchemaTypeString,
				Description: "'keys' (default): coverage of every key. 'split': one key's split (needs tag_key). 'value': one value (needs tag_key and tag_value).",
				Enum:        []any{spendTagsModeKeys, spendTagsModeSplit, spendTagsModeValue},
			},
			"tag_key": {
				Type:        core.ToolSchemaTypeString,
				Description: "The key as mode=keys returns it (AWS keys carry their prefix, for example user:Environment).",
			},
			"tag_value": {
				Type:        core.ToolSchemaTypeString,
				Description: "For mode=value: one value of tag_key, as mode=split returns it.",
			},
			"filters": {
				Type:        core.ToolSchemaTypeArray,
				Description: "Optional: [{\"key\":\"user:Environment\",\"value\":\"production\"}, ...], ANDed; every figure then covers only the bill lines carrying each pair.",
				Items: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"key":   map[string]any{"type": "string"},
						"value": map[string]any{"type": "string"},
					},
				},
			},
			"month": {
				Type:        core.ToolSchemaTypeString,
				Description: "A calendar month, YYYY-MM, as the tab's month picker reads it. Omit for this month.",
			},
			"scope": {
				Type: core.ToolSchemaTypeString,
				Description: "'account' (default): the conversation's account, or the account named by target. " +
					"'all_accounts': every active cloud account the user can read, as the tab shows them.",
				Enum: []any{spendForecastScopeAccount, spendForecastScopeAllAccounts},
			},
		},
		Required: []string{},
	}
}

// InferToolRequestType classifies this tool as read-only so it can be parallelized safely.
func (t SpendTagsTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeRead, nil
}

type spendTagFilter struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type spendTagsRequest struct {
	mode     string
	key      string
	value    string
	month    string
	filters  []spendTagFilter
	accounts []finopsAccount
	names    map[string]string
}

func (t SpendTagsTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbCtx = nbCtx.ForTarget()
	args := input.Arguments
	scope, msg := finopsResolveScope(nbCtx, args, ToolSpendTags)
	if msg != "" {
		return finopsError(msg), nil
	}
	req := spendTagsRequest{names: map[string]string{}}
	req.mode, _ = args["mode"].(string)
	if req.mode == "" {
		req.mode = spendTagsModeKeys
	}
	req.key, _ = args["tag_key"].(string)
	req.value, _ = args["tag_value"].(string)
	switch req.mode {
	case spendTagsModeKeys:
	case spendTagsModeSplit:
		if req.key == "" {
			return finopsError("mode=split needs tag_key: call mode=keys for the keys"), nil
		}
	case spendTagsModeValue:
		if req.key == "" || req.value == "" {
			return finopsError("mode=value needs tag_key and tag_value: call mode=split for the values"), nil
		}
	default:
		return finopsError("mode must be keys, split or value"), nil
	}
	if req.month, msg = finopsMonth(args); msg != "" {
		return finopsError(msg), nil
	}
	var err error
	if req.filters, err = spendTagsFilters(args["filters"]); err != nil {
		return finopsError(err.Error()), nil
	}

	accounts, err := finopsAccounts(nbCtx, scope.AccountID)
	if err != nil {
		return finopsError(fmt.Sprintf("could not read the accounts: %s", err.Error())), nil
	}
	for _, a := range accounts {
		req.names[a.ID] = a.Name
		if finopsIsCloud(a.Provider) {
			req.accounts = append(req.accounts, a)
		}
	}
	if len(req.accounts) == 0 {
		return finopsError("no active cloud account in scope: tags cover cloud accounts only, not Kubernetes clusters"), nil
	}

	var out any
	switch req.mode {
	case spendTagsModeKeys:
		out, err = spendTagsKeys(nbCtx, req)
	case spendTagsModeSplit:
		out, err = spendTagsSplit(nbCtx, req)
	default:
		out, err = spendTagsValue(nbCtx, req)
	}
	if err != nil {
		if nbCtx.Ctx != nil {
			nbCtx.Ctx.GetLogger().Warn("spend_tags: query failed", "error", err, "mode", req.mode)
		}
		return finopsError(fmt.Sprintf("could not read spend by tag: %s. If it says the user lacks permission, tell the user that spend needs the Spend permission.", err.Error())), nil
	}
	if scope.Note != "" {
		if r, ok := out.(spendTagsNoted); ok {
			r.prependNote(scope.Note)
		}
	}
	return finopsJSON(out)
}

type spendTagsNoted interface{ prependNote(string) }

func spendTagsFilters(raw any) ([]spendTagFilter, error) {
	if raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("filters must be a list of {key, value}")
	}
	out := make([]spendTagFilter, 0, len(list))
	for _, item := range list {
		m, _ := item.(map[string]any)
		key, _ := m["key"].(string)
		value, _ := m["value"].(string)
		if key == "" || value == "" {
			return nil, fmt.Errorf("each filter needs a key and a value")
		}
		out = append(out, spendTagFilter{Key: key, Value: value})
	}
	return out, nil
}

// spendTagsWhere is the where clause the view sends: the accounts, the key, the
// month and each filter pair as its own AND term.
func spendTagsWhere(ids []string, key, month string, filters []spendTagFilter) map[string]any {
	where := map[string]any{"account_id": finopsAccountFilter(ids)}
	if key != "" {
		where["tag_key"] = map[string]any{"_eq": key}
	}
	if month != "" {
		where["month"] = map[string]any{"_eq": month}
	}
	if len(filters) > 0 {
		and := make([]map[string]any, 0, len(filters))
		for _, f := range filters {
			and = append(and, map[string]any{"tag_filter_key": map[string]any{"_eq": f.Key}, "tag_filter_value": map[string]any{"_eq": f.Value}})
		}
		where["_and"] = and
	}
	return where
}

const spendTagsRowLimit = 10000

var spendTagKeyColumns = []string{
	"account_id", "currency_type", "tag_key", "covered_spend", "value_count", "data_through",
	"providers", "scope_spend", "scope_accounts", "scope_data_through",
}

func spendTagsReadKeys(nbCtx core.NbToolContext, req spendTagsRequest, key string) ([]map[string]any, error) {
	return finopsRows(nbCtx, "spend_tag_keys_v2", map[string]any{
		"columns": spendTagKeyColumns,
		"where":   spendTagsWhere(finopsAccountIDs(req.accounts), key, req.month, req.filters),
		"limit":   spendTagsRowLimit,
	})
}

// ---- keys ----

type spendTagsCurrency struct {
	CurrencyType string  `json:"currency_type"`
	Tagged       float64 `json:"tagged"`
	Bill         float64 `json:"bill"`
	CoveredPct   float64 `json:"covered_pct"`
	Accounts     int     `json:"accounts"`
	DataThrough  string  `json:"data_through,omitempty"`
}

type spendTagsKey struct {
	Key        string              `json:"tag_key"`
	Label      string              `json:"label"`
	SetBy      string              `json:"set_by"`
	ValueCount int                 `json:"value_count"`
	Clouds     []string            `json:"clouds"`
	LeftOut    string              `json:"clouds_left_out,omitempty"`
	ByCurrency []spendTagsCurrency `json:"by_currency"`
	bestPct    float64
	provider   bool
}

type spendTagsKeysResult struct {
	Mode     string           `json:"mode"`
	Month    string           `json:"month,omitempty"`
	Filters  []spendTagFilter `json:"filters,omitempty"`
	KeyCount int              `json:"key_count"`
	Keys     []spendTagsKey   `json:"keys"`
	Note     string           `json:"note"`
}

func (r *spendTagsKeysResult) prependNote(n string) { r.Note = n + r.Note }

const spendTagsNote = "Each figure is one billing currency: never add currencies together. " +
	"A key is measured against the bill of the active cloud accounts on the clouds that carry it (under filters, their filtered spend), as the FinOps tab does; quote covered_pct as given."

func spendTagsKeys(nbCtx core.NbToolContext, req spendTagsRequest) (any, error) {
	rows, err := spendTagsReadKeys(nbCtx, req, "")
	if err != nil {
		return nil, err
	}
	filtered := map[string]bool{}
	for _, f := range req.filters {
		filtered[f.Key] = true
	}
	allClouds := spendTagsClouds(req.accounts)
	byKey := map[string]*spendTagsKey{}
	covered := map[string]map[string]float64{}
	scopes := map[string]map[string]spendTagsCurrency{}
	for _, row := range rows {
		key := finopsString(row, "tag_key")
		if key == "" || filtered[key] {
			continue
		}
		k := byKey[key]
		if k == nil {
			k = &spendTagsKey{Key: key, Label: spendTagLabel(key), provider: spendTagIsProviderKey(key), SetBy: "people"}
			if k.provider {
				k.SetBy = "cloud provider"
			}
			k.Clouds = spendTagsSplitProviders(finopsString(row, "providers"))
			k.LeftOut = spendTagsLeftOut(k.Clouds, allClouds)
			byKey[key] = k
			covered[key] = map[string]float64{}
			scopes[key] = map[string]spendTagsCurrency{}
		}
		currency := finopsString(row, "currency_type")
		covered[key][currency] += spendForecastFloat(row, "covered_spend")
		if n := int(spendForecastFloat(row, "value_count")); n > k.ValueCount {
			k.ValueCount = n
		}
		scopes[key][currency] = spendTagsCurrency{
			CurrencyType: currency,
			Bill:         spendForecastFloat(row, "scope_spend"),
			Accounts:     int(spendForecastFloat(row, "scope_accounts")),
			DataThrough:  finopsString(row, "scope_data_through"),
		}
	}
	keys := make([]spendTagsKey, 0, len(byKey))
	for key, k := range byKey {
		for currency, c := range scopes[key] {
			c.Tagged = finopsRound(covered[key][currency])
			if c.Bill > 0 {
				c.CoveredPct = math.Round(math.Max(0, math.Min(100, covered[key][currency]/c.Bill*100))*10) / 10
			}
			k.bestPct = math.Max(k.bestPct, c.CoveredPct)
			c.Bill = finopsRound(c.Bill)
			k.ByCurrency = append(k.ByCurrency, c)
		}
		sort.Slice(k.ByCurrency, func(a, b int) bool {
			return spendTagsCurrencyLess(k.ByCurrency[a].CurrencyType, k.ByCurrency[b].CurrencyType)
		})
		keys = append(keys, *k)
	}
	// People's keys before the provider's, then the best covered, as the view orders them.
	sort.Slice(keys, func(a, b int) bool {
		if keys[a].provider != keys[b].provider {
			return !keys[a].provider
		}
		if keys[a].bestPct != keys[b].bestPct {
			return keys[a].bestPct > keys[b].bestPct
		}
		return keys[a].Label < keys[b].Label
	})
	out := &spendTagsKeysResult{Mode: spendTagsModeKeys, Month: req.month, Filters: req.filters, KeyCount: len(keys), Note: spendTagsNote}
	if len(keys) > spendTagsTopKeys {
		keys = keys[:spendTagsTopKeys]
		out.Note += fmt.Sprintf(" Only the %d best-covered keys of %d are listed: say so.", spendTagsTopKeys, out.KeyCount)
	}
	out.Keys = keys
	if len(keys) == 0 {
		out.Note = "No bill line in scope carries a tag for this month. Do not read this as zero spend."
	}
	return out, nil
}

// ---- split ----

type spendTagsSplitRow struct {
	Label     string   `json:"label"`
	Kind      string   `json:"kind"`
	Spend     float64  `json:"spend"`
	Previous  float64  `json:"same_days_last_month"`
	Change    float64  `json:"change"`
	ChangePct *float64 `json:"change_pct"`
	SharePct  float64  `json:"share_pct"`
	Accounts  int      `json:"accounts"`
	Resources int      `json:"resources"`
}

type spendTagsAccountSpend struct {
	AccountID   string  `json:"account_id"`
	AccountName string  `json:"account_name,omitempty"`
	Spend       float64 `json:"spend"`
}

type spendTagsService struct {
	Service   string  `json:"service"`
	Spend     float64 `json:"spend"`
	SharePct  float64 `json:"share_of_untagged_pct"`
	Resources int     `json:"resources"`
}

type spendTagsSplitBlock struct {
	CurrencyType      string                  `json:"currency_type"`
	Bill              float64                 `json:"bill"`
	Accounts          int                     `json:"accounts"`
	DataThrough       string                  `json:"data_through,omitempty"`
	CoveredPct        float64                 `json:"covered_pct"`
	Rows              []spendTagsSplitRow     `json:"rows"`
	UntaggedByService []spendTagsService      `json:"untagged_by_service"`
	UntaggedByAccount []spendTagsAccountSpend `json:"untagged_by_account"`
	CouldCarryTag     float64                 `json:"untagged_could_carry_tag"`
	CannotBeTagged    float64                 `json:"cannot_be_tagged"`
}

type spendTagsSplitResult struct {
	Mode    string                `json:"mode"`
	Key     string                `json:"tag_key"`
	Label   string                `json:"label"`
	Month   string                `json:"month,omitempty"`
	Filters []spendTagFilter      `json:"filters,omitempty"`
	Clouds  []string              `json:"clouds"`
	LeftOut string                `json:"clouds_left_out,omitempty"`
	Blocks  []spendTagsSplitBlock `json:"by_currency"`
	Note    string                `json:"note"`
}

func (r *spendTagsSplitResult) prependNote(n string) { r.Note = n + r.Note }

const spendTagsSplitNote = " A block's rows add up to its bill: the values largest first, then 'Other values' (the rest of them), then the spend without the key. " +
	"Spend without the key splits into untagged_could_carry_tag and cannot_be_tagged (lines with no resource, such as fees, Savings Plans and tax). " +
	"same_days_last_month is the same days of the month before; change_pct is null when there was nothing then."

type spendTagsAcc struct {
	mtd, lm   float64
	accounts  map[string]bool
	byAccount map[string]float64
	resources int
}

func newSpendTagsAcc() *spendTagsAcc {
	return &spendTagsAcc{accounts: map[string]bool{}, byAccount: map[string]float64{}}
}

func (a *spendTagsAcc) add(row map[string]any) {
	mtd, lm := spendForecastFloat(row, "mtd_spend"), spendForecastFloat(row, "lm_same_period_spend")
	id := finopsString(row, "account_id")
	a.mtd += mtd
	a.lm += lm
	if mtd != 0 || lm != 0 {
		a.accounts[id] = true
	}
	if mtd != 0 {
		a.byAccount[id] += mtd
	}
	a.resources += int(spendForecastFloat(row, "resource_count"))
}

func (a *spendTagsAcc) row(label, kind string, total float64) spendTagsSplitRow {
	r := spendTagsSplitRow{
		Label: label, Kind: kind, Spend: finopsRound(a.mtd), Previous: finopsRound(a.lm),
		Change: finopsRound(a.mtd - a.lm), Accounts: len(a.accounts), Resources: a.resources,
	}
	if a.lm != 0 {
		pct := math.Round((a.mtd-a.lm)/math.Abs(a.lm)*1000) / 10
		r.ChangePct = &pct
	}
	if total != 0 {
		r.SharePct = math.Round(a.mtd/total*1000) / 10
	}
	return r
}

func spendTagsSplit(nbCtx core.NbToolContext, req spendTagsRequest) (any, error) {
	keyRows, err := spendTagsReadKeys(nbCtx, req, req.key)
	if err != nil {
		return nil, err
	}
	out := &spendTagsSplitResult{Mode: spendTagsModeSplit, Key: req.key, Label: spendTagLabel(req.key), Month: req.month, Filters: req.filters, Note: spendTagsNote + spendTagsSplitNote}
	if len(keyRows) == 0 {
		out.Note = "No bill line in scope carries " + req.key + " this month: check the key with mode=keys. Do not read this as zero spend."
		out.Blocks = []spendTagsSplitBlock{}
		return out, nil
	}
	out.Clouds = spendTagsSplitProviders(finopsString(keyRows[0], "providers"))
	out.LeftOut = spendTagsLeftOut(out.Clouds, spendTagsClouds(req.accounts))
	ids := spendTagsKeyAccounts(req.accounts, keyRows)
	rows, err := finopsRows(nbCtx, "spend_tag_values_v2", map[string]any{
		"columns": []string{"account_id", "currency_type", "row_kind", "tag_value", "resource_service_name", "mtd_spend", "lm_same_period_spend", "resource_count", "data_through"},
		"where":   spendTagsWhere(ids, req.key, req.month, req.filters),
		"limit":   spendTagsRowLimit,
	})
	if err != nil {
		return nil, err
	}
	for _, scope := range spendTagsScopes(keyRows) {
		out.Blocks = append(out.Blocks, spendTagsBuildBlock(rows, scope, out.Label, req.names))
	}
	return out, nil
}

// spendTagsScopes is the key's bill per currency, as the server scopes it,
// leaving out a currency with no spend: it has nothing to split.
func spendTagsScopes(keyRows []map[string]any) []spendTagsCurrency {
	byCurrency := map[string]spendTagsCurrency{}
	for _, row := range keyRows {
		currency := finopsString(row, "currency_type")
		byCurrency[currency] = spendTagsCurrency{
			CurrencyType: currency,
			Bill:         spendForecastFloat(row, "scope_spend"),
			Accounts:     int(spendForecastFloat(row, "scope_accounts")),
			DataThrough:  finopsString(row, "scope_data_through"),
		}
	}
	out := []spendTagsCurrency{}
	for _, c := range byCurrency {
		if c.Bill != 0 {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(a, b int) bool { return spendTagsCurrencyLess(out[a].CurrencyType, out[b].CurrencyType) })
	return out
}

func spendTagsBuildBlock(rows []map[string]any, scope spendTagsCurrency, label string, names map[string]string) spendTagsSplitBlock {
	values := map[string]*spendTagsAcc{}
	other, none, otherServices, noResource := newSpendTagsAcc(), newSpendTagsAcc(), newSpendTagsAcc(), newSpendTagsAcc()
	services := map[string]*spendTagsAcc{}
	for _, row := range rows {
		if finopsString(row, "currency_type") != scope.CurrencyType {
			continue
		}
		value, hasValue := row["tag_value"].(string)
		service, hasService := row["resource_service_name"].(string)
		switch kind := finopsString(row, "row_kind"); {
		case kind == "value" && hasValue:
			if values[value] == nil {
				values[value] = newSpendTagsAcc()
			}
			values[value].add(row)
		case kind == "other_values":
			other.add(row)
		case kind == "untagged_no_resource":
			none.add(row)
			noResource.add(row)
		default:
			none.add(row)
			if kind == "untagged" && hasService {
				if services[service] == nil {
					services[service] = newSpendTagsAcc()
				}
				services[service].add(row)
			} else {
				otherServices.add(row)
			}
		}
	}
	block := spendTagsSplitBlock{
		CurrencyType: scope.CurrencyType, Bill: finopsRound(scope.Bill), Accounts: scope.Accounts, DataThrough: scope.DataThrough,
		Rows: []spendTagsSplitRow{}, UntaggedByService: []spendTagsService{}, UntaggedByAccount: []spendTagsAccountSpend{},
	}
	coveredSum := other.mtd
	for value, acc := range values {
		block.Rows = append(block.Rows, acc.row(value, "value", scope.Bill))
		coveredSum += acc.mtd
	}
	sort.Slice(block.Rows, func(a, b int) bool {
		if block.Rows[a].Spend != block.Rows[b].Spend {
			return block.Rows[a].Spend > block.Rows[b].Spend
		}
		return block.Rows[a].Label < block.Rows[b].Label
	})
	if len(other.accounts) > 0 {
		block.Rows = append(block.Rows, other.row("Other values", "other", scope.Bill))
	}
	if len(none.accounts) > 0 {
		block.Rows = append(block.Rows, none.row("No "+label+" tag", "none", scope.Bill))
	}
	share := func(v float64) float64 {
		if none.mtd == 0 {
			return 0
		}
		return math.Round(v/none.mtd*1000) / 10
	}
	for service, acc := range services {
		block.UntaggedByService = append(block.UntaggedByService, spendTagsService{Service: service, Spend: finopsRound(acc.mtd), SharePct: share(acc.mtd), Resources: acc.resources})
	}
	sort.Slice(block.UntaggedByService, func(a, b int) bool {
		x, y := block.UntaggedByService[a], block.UntaggedByService[b]
		if x.Spend != y.Spend {
			return x.Spend > y.Spend
		}
		return x.Service < y.Service
	})
	if len(otherServices.accounts) > 0 {
		block.UntaggedByService = append(block.UntaggedByService, spendTagsService{Service: "Other services", Spend: finopsRound(otherServices.mtd), SharePct: share(otherServices.mtd), Resources: otherServices.resources})
	}
	block.UntaggedByAccount = spendTagsByAccount(none.byAccount, names)
	block.CannotBeTagged = finopsRound(noResource.mtd)
	block.CouldCarryTag = finopsRound(none.mtd - noResource.mtd)
	if scope.Bill > 0 {
		block.CoveredPct = math.Round(math.Max(0, math.Min(100, coveredSum/scope.Bill*100))*10) / 10
	}
	return block
}

// ---- value ----

type spendTagsValueResult struct {
	Mode         string                `json:"mode"`
	Key          string                `json:"tag_key"`
	Value        string                `json:"tag_value"`
	Month        string                `json:"month,omitempty"`
	Filters      []spendTagFilter      `json:"filters,omitempty"`
	ByCurrency   []spendTagsValueBlock `json:"by_currency"`
	TopResources []map[string]any      `json:"top_resources"`
	Note         string                `json:"note"`
}

type spendTagsValueBlock struct {
	CurrencyType string                  `json:"currency_type"`
	Spend        float64                 `json:"spend"`
	ByAccount    []spendTagsAccountSpend `json:"by_account"`
	ByService    []spendTagsService      `json:"by_service"`
}

func (r *spendTagsValueResult) prependNote(n string) { r.Note = n + r.Note }

func spendTagsValue(nbCtx core.NbToolContext, req spendTagsRequest) (any, error) {
	keyRows, err := spendTagsReadKeys(nbCtx, req, req.key)
	if err != nil {
		return nil, err
	}
	ids := spendTagsKeyAccounts(req.accounts, keyRows)
	// One value's spend by service: the split by service of the bill lines
	// carrying key = value and the filters, so it adds up to the value's row.
	filters := append([]spendTagFilter{{Key: req.key, Value: req.value}}, req.filters...)
	rows, err := finopsRows(nbCtx, "spend_tag_values_v2", map[string]any{
		"columns": []string{"account_id", "currency_type", "row_kind", "tag_value", "mtd_spend", "lm_same_period_spend", "resource_count"},
		"where":   spendTagsWhere(ids, spendTagsServiceKey, req.month, filters),
		"limit":   spendTagsRowLimit,
	})
	if err != nil {
		return nil, err
	}
	resources, err := finopsRows(nbCtx, "spend_tag_resources_v2", map[string]any{
		"columns": []string{"account_id", "currency_type", "resource_service_name", "resource_id", "resource_name", "mtd_spend"},
		"where": func() map[string]any {
			w := spendTagsWhere(ids, req.key, req.month, req.filters)
			w["tag_value"] = map[string]any{"_eq": req.value}
			return w
		}(),
		"limit": spendTagsRowLimit,
	})
	if err != nil {
		return nil, err
	}
	out := &spendTagsValueResult{Mode: spendTagsModeValue, Key: req.key, Value: req.value, Month: req.month, Filters: req.filters,
		ByCurrency: []spendTagsValueBlock{}, TopResources: []map[string]any{},
		Note: spendTagsNote + " by_service and by_account each add up to the value's spend in that currency; top_resources are its largest resources, up to 10 per currency."}
	type acc struct {
		total     float64
		byAccount map[string]float64
		services  map[string]*spendTagsAcc
	}
	byCurrency := map[string]*acc{}
	for _, row := range rows {
		currency := finopsString(row, "currency_type")
		a := byCurrency[currency]
		if a == nil {
			a = &acc{byAccount: map[string]float64{}, services: map[string]*spendTagsAcc{}}
			byCurrency[currency] = a
		}
		mtd := spendForecastFloat(row, "mtd_spend")
		a.total += mtd
		if mtd != 0 {
			a.byAccount[finopsString(row, "account_id")] += mtd
		}
		service := "Other services"
		if v, ok := row["tag_value"].(string); ok && finopsString(row, "row_kind") == "value" {
			service = v
		} else if finopsString(row, "row_kind") != "other_values" {
			service = "Untagged"
		}
		if a.services[service] == nil {
			a.services[service] = newSpendTagsAcc()
		}
		a.services[service].add(row)
	}
	for currency, a := range byCurrency {
		if a.total == 0 {
			continue
		}
		block := spendTagsValueBlock{CurrencyType: currency, Spend: finopsRound(a.total), ByAccount: spendTagsByAccount(a.byAccount, req.names), ByService: []spendTagsService{}}
		for service, s := range a.services {
			if s.mtd == 0 {
				continue
			}
			block.ByService = append(block.ByService, spendTagsService{Service: service, Spend: finopsRound(s.mtd), SharePct: math.Round(s.mtd/a.total*1000) / 10, Resources: s.resources})
		}
		sort.Slice(block.ByService, func(x, y int) bool { return block.ByService[x].Spend > block.ByService[y].Spend })
		out.ByCurrency = append(out.ByCurrency, block)
	}
	sort.Slice(out.ByCurrency, func(a, b int) bool {
		return spendTagsCurrencyLess(out.ByCurrency[a].CurrencyType, out.ByCurrency[b].CurrencyType)
	})
	// Amounts in different currencies do not compare: the top resources are taken per currency.
	sort.SliceStable(resources, func(a, b int) bool {
		ca, cb := finopsString(resources[a], "currency_type"), finopsString(resources[b], "currency_type")
		if ca != cb {
			return spendTagsCurrencyLess(ca, cb)
		}
		return spendForecastFloat(resources[a], "mtd_spend") > spendForecastFloat(resources[b], "mtd_spend")
	})
	taken := map[string]int{}
	for _, r := range resources {
		currency := finopsString(r, "currency_type")
		if taken[currency] == spendTagsTopResources {
			continue
		}
		taken[currency]++
		out.TopResources = append(out.TopResources, map[string]any{
			"account_name":  req.names[finopsString(r, "account_id")],
			"currency_type": finopsString(r, "currency_type"),
			"service":       r["resource_service_name"],
			"resource_id":   finopsString(r, "resource_id"),
			"resource_name": r["resource_name"],
			"spend":         finopsRound(spendForecastFloat(r, "mtd_spend")),
		})
	}
	if len(out.ByCurrency) == 0 {
		out.Note = "No bill line in scope carries " + req.key + " = " + req.value + " this month: check the value with mode=split."
	}
	return out, nil
}

// ---- helpers ----

// spendTagsKeyAccounts is the accounts on the clouds that carry the key, the
// accounts the view reads a key's split and values over; all of them when the
// key has no rows.
func spendTagsKeyAccounts(accounts []finopsAccount, keyRows []map[string]any) []string {
	clouds := []string{}
	if len(keyRows) > 0 {
		clouds = spendTagsSplitProviders(finopsString(keyRows[0], "providers"))
	}
	ids := []string{}
	for _, a := range accounts {
		if len(clouds) == 0 || spendTagsHasCloud(clouds, a.Provider) {
			ids = append(ids, a.ID)
		}
	}
	return ids
}

// spendTagLabel drops the CUR prefix of a person's AWS key: user:Team reads as Team.
func spendTagLabel(key string) string { return strings.TrimPrefix(key, "user:") }

// spendTagIsProviderKey reports a key the cloud provider sets itself.
func spendTagIsProviderKey(key string) bool {
	for _, p := range []string{"aws:", "goog-", "system:"} {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// USD first, then the rest alphabetically: amounts in different currencies do not compare.
func spendTagsCurrencyLess(a, b string) bool {
	if (a == "USD") != (b == "USD") {
		return a == "USD"
	}
	return a < b
}

func spendTagsSplitProviders(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.ToUpper(p))
		}
	}
	sort.Strings(out)
	return out
}

func spendTagsClouds(accounts []finopsAccount) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, a := range accounts {
		p := strings.ToUpper(a.Provider)
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func spendTagsHasCloud(clouds []string, provider string) bool {
	for _, c := range clouds {
		if strings.EqualFold(c, provider) {
			return true
		}
	}
	return false
}

// spendTagsLeftOut names the clouds in scope a key leaves out, as the view's
// header does: a cloud whose tags are not read says so rather than reading as untagged.
func spendTagsLeftOut(used, all []string) string {
	if len(used) == 0 {
		return ""
	}
	var noLine, notRead []string
	for _, c := range all {
		if spendTagsHasCloud(used, c) {
			continue
		}
		if finopsTagsNotRead(c) {
			notRead = append(notRead, c)
		} else {
			noLine = append(noLine, c)
		}
	}
	if len(noLine) == 0 && len(notRead) == 0 {
		return ""
	}
	parts := []string{strings.Join(used, " and ") + " accounts only"}
	if len(noLine) == 1 {
		parts = append(parts, noLine[0]+" has no line with this key")
	} else if len(noLine) > 1 {
		parts = append(parts, strings.Join(noLine, " and ")+" have no line with this key")
	}
	if len(notRead) > 0 {
		parts = append(parts, strings.Join(notRead, " and ")+" tags aren't read yet")
	}
	return strings.Join(parts, "; ")
}

func spendTagsByAccount(byAccount map[string]float64, names map[string]string) []spendTagsAccountSpend {
	out := make([]spendTagsAccountSpend, 0, len(byAccount))
	for id, v := range byAccount {
		out = append(out, spendTagsAccountSpend{AccountID: id, AccountName: names[id], Spend: finopsRound(v)})
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Spend != out[b].Spend {
			return out[a].Spend > out[b].Spend
		}
		return out[a].AccountID < out[b].AccountID
	})
	return out
}
