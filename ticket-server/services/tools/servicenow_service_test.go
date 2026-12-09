package tools

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/tickets-server/models"
	"nudgebee/tickets-server/services/ticket"

	"github.com/gin-gonic/gin"
)

func TestMarkdownToPlainText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain passthrough", "hello world", "hello world"},
		{"bold asterisks", "check the **docs** now", "check the docs now"},
		{"bold underscores", "see __readme__ first", "see readme first"},
		{"italic asterisks", "it is *urgent* today", "it is urgent today"},
		{"italic underscores", "word _emphasis_ here", "word emphasis here"},
		{"header", "# Root Cause\nPod OOM killed", "Root Cause\nPod OOM killed"},
		{"bullets", "- first\n- second", "• first\n• second"},
		{"link", "see [docs](https://x.y) please", "see docs (https://x.y) please"},
		{"image", "![logo](https://x/y.png) after", "logo after"},
		{"inline code", "run `kubectl get pods` now", "run kubectl get pods now"},
		{
			"code fence",
			"before\n```go\nfmt.Println(\"hi\")\n```\nafter",
			"before\nfmt.Println(\"hi\")\n\nafter",
		},
		{"horizontal rule", "above\n---\nbelow", "above\n\nbelow"},
		{"collapse blank lines", "a\n\n\n\nb", "a\n\nb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := markdownToPlainText(tc.in)
			if got != tc.want {
				t.Errorf("markdownToPlainText(%q)\n  got  %q\n  want %q", tc.in, got, tc.want)
			}
		})
	}
}

// Verifies that ServiceNowService.Get fetches a single record via the Table API
// using sysparm_display_value=all, populates the typed Ticket fields by
// preferring display_value for human-facing fields and value for state/urgency
// codes, and stores the full record in Ticket.Raw including u_* custom fields
// and reference fields in {value, display_value} shape.
func TestServiceNowService_Get_PopulatesRawWithAllFields(t *testing.T) {
	// Stub SNOW Table API
	var capturedQuery string
	var capturedAuth string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedQuery = r.URL.RawQuery
		capturedAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
		  "result": [
		    {
		      "sys_id":            "abc123",
		      "number":            "INC0010072",
		      "short_description": "[NB-TEST] enrichment",
		      "description":       "verifying raw passthrough",
		      "state":             {"value": "1", "display_value": "New"},
		      "urgency":           {"value": "2", "display_value": "2 - Medium"},
		      "sys_created_on":    "2026-05-04 18:29:04",
		      "sys_updated_on":    "2026-05-05 09:15:00",
		      "assigned_to":       {"value": "u-1", "display_value": "Alice Smith"},
		      "opened_by":         {"value": "u-2", "display_value": "Bob Jones"},
		      "cmdb_ci":           {"value": "ci-sys-id", "display_value": "Storage Area Network 001"},
		      "business_service":  {"value": "bs-sys-id", "display_value": "Email"},
		      "u_cloud_technology": "AWS",
		      "u_emea_incident_id": "EMEA-42",
		      "u_environment":      ""
		    }
		  ]
		}`))
	}))
	defer stub.Close()

	svc := &ServiceNowService{}
	cfg := models.TicketConfigurations{
		URL:      stub.URL, // bare URL — Get must accept http:// without forcing https://
		Username: "alice",
		Password: "secret",
	}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	got, err := svc.Get(ctx, cfg, "INC0010072")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	// Authorization must be HTTP Basic with the configured creds.
	if !strings.HasPrefix(capturedAuth, "Basic ") {
		t.Errorf("Authorization = %q, want Basic prefix", capturedAuth)
	}

	// Query must request all display values, exclude reference links, and
	// match by number — this is what gives us cmdb_ci/business_service/u_*.
	for _, want := range []string{
		"sysparm_display_value=all",
		"sysparm_exclude_reference_link=true",
		"sysparm_query=number%3DINC0010072",
		"sysparm_limit=1",
	} {
		if !strings.Contains(capturedQuery, want) {
			t.Errorf("query missing %q; full=%s", want, capturedQuery)
		}
	}

	// Typed fields: short_description and number passthrough; state/urgency
	// must use the raw value side so existing mapping logic (1 -> New,
	// 2 -> nudgebee priority) keeps working.
	if got.TicketID != "INC0010072" {
		t.Errorf("TicketID = %q, want INC0010072", got.TicketID)
	}
	if got.Title != "[NB-TEST] enrichment" {
		t.Errorf("Title = %q", got.Title)
	}
	if got.Status != "New" {
		t.Errorf("Status = %q, want New (mapped from state.value=1)", got.Status)
	}
	if got.Platform != "servicenow" {
		t.Errorf("Platform = %q", got.Platform)
	}

	// Normalized metadata promoted to top-level fields (issue #32155):
	// reference fields resolve to display_value, single assignee mirrors into
	// the Assignees list, and SNOW datetimes parse into *time.Time.
	if got.Assignee != "Alice Smith" {
		t.Errorf("Assignee = %q, want Alice Smith (assigned_to.display_value)", got.Assignee)
	}
	if len(got.Assignees) != 1 || got.Assignees[0] != "Alice Smith" {
		t.Errorf("Assignees = %v, want [Alice Smith]", got.Assignees)
	}
	if got.Reporter != "Bob Jones" {
		t.Errorf("Reporter = %q, want Bob Jones (opened_by.display_value)", got.Reporter)
	}
	if got.CreatedAt == nil || got.CreatedAt.Format("2006-01-02 15:04:05") != "2026-05-04 18:29:04" {
		t.Errorf("CreatedAt = %v, want 2026-05-04 18:29:04", got.CreatedAt)
	}
	if got.UpdatedAt == nil || got.UpdatedAt.Format("2006-01-02 15:04:05") != "2026-05-05 09:15:00" {
		t.Errorf("UpdatedAt = %v, want 2026-05-05 09:15:00", got.UpdatedAt)
	}

	// Raw must carry every field from the API verbatim, including the
	// reference-shape (cmdb_ci / business_service) and u_* customs.
	if got.Raw == nil {
		t.Fatal("Raw is nil; expected full record")
	}
	if cmdb, ok := got.Raw["cmdb_ci"].(map[string]any); !ok {
		t.Errorf("Raw.cmdb_ci is not a map: %T", got.Raw["cmdb_ci"])
	} else if cmdb["display_value"] != "Storage Area Network 001" {
		t.Errorf("Raw.cmdb_ci.display_value = %v", cmdb["display_value"])
	}
	if bs, ok := got.Raw["business_service"].(map[string]any); !ok || bs["display_value"] != "Email" {
		t.Errorf("Raw.business_service shape unexpected: %v", got.Raw["business_service"])
	}
	if got.Raw["u_cloud_technology"] != "AWS" {
		t.Errorf("Raw.u_cloud_technology = %v", got.Raw["u_cloud_technology"])
	}
	if _, ok := got.Raw["u_emea_incident_id"]; !ok {
		t.Errorf("Raw missing u_emea_incident_id; got keys: %v", mapKeys(got.Raw))
	}

	// JSON round-trip: Raw must serialize to the response body so the
	// runbook-server side can mapstructure-decode it.
	out, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), `"raw"`) {
		t.Errorf("Marshalled JSON missing \"raw\" key: %s", string(out))
	}
}

// Verifies that ticket IDs containing SNOW query operators are rejected
// before composing the request. Without this guard, "INC1^statefired" or
// similar would let an attacker rewrite the WHERE clause and exfiltrate
// records they shouldn't see.
func TestServiceNowService_Get_RejectsQueryInjection(t *testing.T) {
	// Hit count must stay zero — request should never reach SNOW.
	var hits int
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"result":[]}`))
	}))
	defer stub.Close()

	svc := &ServiceNowService{}
	cfg := models.TicketConfigurations{URL: stub.URL, Username: "u", Password: "p"}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	for _, malicious := range []string{
		`INC0010072^state=resolved`,
		`INC0010072^ORnumberSTARTSWITHINC`,
		`INC0010072!=`,
		`anything<5`,
	} {
		t.Run(malicious, func(t *testing.T) {
			_, err := svc.Get(ctx, cfg, malicious)
			if err == nil {
				t.Errorf("expected error for malicious ticket id %q, got nil", malicious)
			}
			if !strings.Contains(err.Error(), "invalid ticket ID") {
				t.Errorf("error = %v, want 'invalid ticket ID' wrapping", err)
			}
		})
	}

	if hits != 0 {
		t.Errorf("malicious id reached SNOW (hits=%d); sanitizer must short-circuit before request", hits)
	}
}

// Verifies that Get returns a clear error when the SNOW Table API responds
// with no matching record (empty result array). Workflows depend on this
// for graceful degradation when a referenced ticket has been deleted.
func TestServiceNowService_Get_NotFound(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result": []}`))
	}))
	defer stub.Close()

	svc := &ServiceNowService{}
	cfg := models.TicketConfigurations{URL: stub.URL, Username: "u", Password: "p"}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	_, err := svc.Get(ctx, cfg, "INC9999999")
	if err == nil || !strings.Contains(err.Error(), "incident not found") {
		t.Errorf("expected 'incident not found' error, got %v", err)
	}
	if !errors.Is(err, ticket.ErrNotFound) {
		t.Errorf("err = %v, want it to wrap ticket.ErrNotFound (so sync can skip it without counting toward its failure-abort guard)", err)
	}
}

// Verifies refOrString prefers display_value for reference-shape fields
// while falling back to value when display_value is empty, and passes
// scalar strings through unchanged.
func TestRefOrString(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"plain string", "INC0010072", "INC0010072"},
		{"ref with display_value", map[string]any{"value": "abc", "display_value": "Storage SAN"}, "Storage SAN"},
		{"ref with empty display, falls to value", map[string]any{"value": "fallback", "display_value": ""}, "fallback"},
		{"ref with only value", map[string]any{"value": "raw-only"}, "raw-only"},
		{"nil", nil, ""},
		{"unexpected type (number)", float64(42), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := refOrString(tc.in); got != tc.want {
				t.Errorf("refOrString(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// Verifies refValue returns the database value side regardless of shape —
// callers (state, urgency mappers) rely on raw codes like "1" not "New".
func TestRefValue(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"plain string", "1", "1"},
		{"ref shape", map[string]any{"value": "1", "display_value": "New"}, "1"},
		{"ref with no value", map[string]any{"display_value": "New"}, ""},
		{"nil", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := refValue(tc.in); got != tc.want {
				t.Errorf("refValue(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func TestFetchServiceNowIncidentCreateMeta_Structure(t *testing.T) {
	// Point at a closed port so the live sys_user fetch fails fast; the create-meta
	// template must still build (assignee just stays empty — graceful degradation).
	cfg := models.TicketConfigurations{URL: "127.0.0.1:1", Username: "u", Password: "p"}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	res, err := FetchServiceNowIncidentCreateMeta(ctx, cfg, "incident")
	if err != nil {
		t.Fatalf("FetchServiceNowIncidentCreateMeta returned error: %v", err)
	}
	data, ok := res.(map[string]interface{})["data"].([]Template)
	if !ok || len(data) != 1 {
		t.Fatalf("expected one ServiceNow template, got %#v", res)
	}
	fields := data[0].Fields

	urgency, ok := fields["urgency"]
	if !ok {
		t.Fatal("urgency field missing")
	}
	if urgency.Group != "" {
		t.Errorf("urgency must not be a severity source, group = %q", urgency.Group)
	}
	if len(urgency.AllowedValues) != 3 {
		t.Fatalf("urgency should expose 3 options, got %d", len(urgency.AllowedValues))
	}
	// Values are the High/Medium/Low names; serviceNowLevelCode maps them to 1/2/3.
	wantValues := map[string]bool{"High": true, "Medium": true, "Low": true}
	for _, v := range urgency.AllowedValues {
		val := v.(map[string]interface{})["value"].(string)
		if !wantValues[val] {
			t.Errorf("unexpected urgency value %q", val)
		}
	}

	impact, ok := fields["impact"]
	if !ok {
		t.Fatal("impact field missing")
	}
	if impact.Required || urgency.Required {
		t.Error("impact and urgency must be optional; create supplies the defaults")
	}
	if impact.Group != "" || len(impact.AllowedValues) != 3 {
		t.Errorf("impact should be a plain 3-option select, got group %q with %d options", impact.Group, len(impact.AllowedValues))
	}

	if _, ok := fields["labels"]; ok {
		t.Error("ServiceNow must not expose a labels field")
	}
	if fields["summary"].Group != FieldGroupTitle {
		t.Errorf("summary group = %q, want %q", fields["summary"].Group, FieldGroupTitle)
	}
	if fields["description"].Group != FieldGroupDescription {
		t.Errorf("description group = %q, want %q", fields["description"].Group, FieldGroupDescription)
	}
	if _, ok := fields["assignee"]; !ok {
		t.Error("assignee field should be present even when the user fetch fails")
	}
}

// List asks the Table API for one row past the page to learn whether another
// page exists, and trims that row from the result.
func TestServiceNowService_List_SetsHasMoreFromOverflowRow(t *testing.T) {
	for _, tt := range []struct {
		name        string
		rows        int
		wantTickets int
		wantHasMore bool
		wantTotal   int
	}{
		{"more pages", 3, 2, true, 0},
		{"exact last page", 2, 2, false, 12},
		{"short last page", 1, 1, false, 11},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var capturedQuery string
			stub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedQuery = r.URL.RawQuery
				w.Header().Set("Content-Type", "application/json")
				var recs []string
				for i := 0; i < tt.rows; i++ {
					recs = append(recs, `{"sys_id":"s","number":"INC00`+string(rune('0'+i))+`","short_description":"d","state":"1","priority":"3","sys_created_on":"2026-05-04 18:29:04"}`)
				}
				_, _ = w.Write([]byte(`{"result":[` + strings.Join(recs, ",") + `]}`))
			}))
			defer stub.Close()
			orig := http.DefaultTransport
			http.DefaultTransport = stub.Client().Transport
			defer func() { http.DefaultTransport = orig }()

			svc := &ServiceNowService{}
			cfg := models.TicketConfigurations{URL: stub.URL, Username: "u", Password: "p"}
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

			got, err := svc.List(ctx, cfg, models.ListParams{Limit: 2, Offset: 10})
			if err != nil {
				t.Fatalf("List() error = %v", err)
			}
			if !strings.Contains(capturedQuery, "sysparm_limit=3") {
				t.Errorf("expected limit+1 in query, got %s", capturedQuery)
			}
			if len(got.Tickets) != tt.wantTickets {
				t.Errorf("tickets = %d, want %d", len(got.Tickets), tt.wantTickets)
			}
			if got.HasMore != tt.wantHasMore {
				t.Errorf("HasMore = %v, want %v", got.HasMore, tt.wantHasMore)
			}
			if got.Total != tt.wantTotal {
				t.Errorf("Total = %d, want %d", got.Total, tt.wantTotal)
			}
		})
	}
}

func TestServiceNowService_GetComments_ReadsJournal(t *testing.T) {
	var journalQuery string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "sys_journal_field") {
			journalQuery = r.URL.Query().Get("sysparm_query")
			_, _ = w.Write([]byte(`{"result":[
			  {"value":"first note","sys_created_by":"alice","sys_created_on":"2026-05-04 18:29:04"},
			  {"value":"customer reply","sys_created_by":"bob","sys_created_on":"2026-05-04 19:00:00"}]}`))
			return
		}
		if strings.Contains(r.URL.Path, "sys_attachment") {
			_, _ = w.Write([]byte(`{"result":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":[{"sys_id":"abc123","number":"ACME0001234"}]}`))
	}))
	defer stub.Close()

	svc := &ServiceNowService{}
	cfg := models.TicketConfigurations{URL: stub.URL, Username: "u", Password: "p"}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	comments, err := svc.GetComments(ctx, cfg, "ACME0001234")
	if err != nil {
		t.Fatalf("GetComments: %v", err)
	}
	if len(comments) != 2 || comments[0].Comment != "first note" || comments[1].Author != "bob" {
		t.Errorf("unexpected comments: %+v", comments)
	}
	if !strings.Contains(journalQuery, "element_id=abc123") || !strings.Contains(journalQuery, "elementINcomments,work_notes") {
		t.Errorf("journal query = %q", journalQuery)
	}
}

func TestGetNudgebeeSeverity(t *testing.T) {
	for in, want := range map[string]string{"1": "Highest", "2": "High", "3": "Medium", "4": "Low", "5": "Lowest", "": "Low", "9": "Low"} {
		if got := getNudgebeeSeverity(in); got != want {
			t.Errorf("getNudgebeeSeverity(%q) = %q, want %q", in, got, want)
		}
	}
}

// Get/List read an existing incident's priority, so a blank reading (field
// absent, or hidden by the service account's ACL) must surface as "unknown"
// (""), not getNudgebeeSeverity's own caller-omitted-value default of "Low" —
// otherwise the ticket-status sync job (which treats any non-blank Severity
// as authoritative) would silently downgrade a correctly stored severity to
// "Low" every time ServiceNow's priority field can't be read.
func TestSeverityFromExistingRecord_BlankPriorityIsUnknownNotLow(t *testing.T) {
	if got := severityFromExistingRecord(""); got != "" {
		t.Errorf("severityFromExistingRecord(\"\") = %q, want \"\" (unknown)", got)
	}
	if got := severityFromExistingRecord("3"); got != "Medium" {
		t.Errorf("severityFromExistingRecord(\"3\") = %q, want Medium", got)
	}
}

func TestAddServiceNowIncidentComment_RejectsInvalidID(t *testing.T) {
	cfg := models.TicketConfigurations{URL: "https://example.invalid", Username: "u", Password: "p"}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	err := AddServiceNowIncidentComment(ctx, cfg, models.Ticket{TicketID: "INC1^state=6", Comment: "x"})
	if err == nil || !strings.Contains(err.Error(), "invalid incident ID") {
		t.Errorf("expected invalid incident ID error, got %v", err)
	}
}

func TestGetServiceNowPriorityLevel_InverseOfSeverity(t *testing.T) {
	for _, sev := range []string{"Highest", "High", "Medium", "Low", "Lowest"} {
		if got := getNudgebeeSeverity(getServiceNowPriorityLevel(sev)); got != sev {
			t.Errorf("round trip %q -> %q", sev, got)
		}
	}
	if getServiceNowPriorityLevel("bogus") != "" {
		t.Error("unknown severity must not map to a priority")
	}
}

func TestServiceNowService_List_RejectsUnknownPriority(t *testing.T) {
	svc := &ServiceNowService{}
	cfg := models.TicketConfigurations{URL: "https://example.invalid", Username: "u", Password: "p"}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	_, err := svc.List(ctx, cfg, models.ListParams{Priority: "bogus", Limit: 10})
	if err == nil || !strings.Contains(err.Error(), "unsupported priority filter") {
		t.Errorf("expected unsupported priority filter error, got %v", err)
	}
}

func TestServiceNowSeverityHelpers_AreCaseInsensitive(t *testing.T) {
	want := map[string]string{
		"highest": "1", "critical": "1", "high": "2", "medium": "3", "low": "4", "lowest": "5",
	}
	for name, level := range want {
		for _, spelling := range []string{name, strings.ToUpper(name), strings.ToUpper(name[:1]) + name[1:]} {
			if got := getServiceNowPriorityLevel(spelling); got != level {
				t.Errorf("filter(%q) = %s, want %s", spelling, got, level)
			}
		}
	}
}

func TestServiceNowCreateBody_UsesImpactAndUrgencyOnly(t *testing.T) {
	// Severity must never influence the pair, whatever it says.
	tk := models.Ticket{Severity: "Highest", AdditionalFields: map[string]interface{}{"impact": "3", "urgency": "1"}}
	body, _ := serviceNowCreateBody(tk)
	if body["impact"] != "3" || body["urgency"] != "1" {
		t.Errorf("impact=%s urgency=%s, want 3 and 1", body["impact"], body["urgency"])
	}

	// The workflow builder sends option names.
	body, _ = serviceNowCreateBody(models.Ticket{AdditionalFields: map[string]interface{}{"impact": "Low", "urgency": "High"}})
	if body["impact"] != "3" || body["urgency"] != "1" {
		t.Errorf("workflow impact=%s urgency=%s, want 3 and 1", body["impact"], body["urgency"])
	}

	// The Nubi ticket tool sends selects as {"id": "<code>"}.
	body, _ = serviceNowCreateBody(models.Ticket{AdditionalFields: map[string]interface{}{
		"impact": map[string]interface{}{"id": "3"}, "urgency": map[string]interface{}{"id": "1"},
	}})
	if body["impact"] != "3" || body["urgency"] != "1" {
		t.Errorf("nubi impact=%s urgency=%s, want 3 and 1", body["impact"], body["urgency"])
	}

	// Nothing supplied: Impact Medium, Urgency Low, and severity is not consulted.
	body, _ = serviceNowCreateBody(models.Ticket{Severity: "Highest"})
	if body["impact"] != "2" || body["urgency"] != "3" {
		t.Errorf("default impact=%s urgency=%s, want 2 and 3", body["impact"], body["urgency"])
	}
}

func TestServiceNowSeverityFromLevels(t *testing.T) {
	// impact, urgency -> severity, per the Impact x Urgency table (1 = High, 3 = Low).
	for _, c := range [][3]string{
		{"1", "1", "Highest"}, {"2", "1", "High"}, {"3", "1", "Medium"},
		{"1", "2", "High"}, {"2", "2", "Medium"}, {"3", "2", "Low"},
		{"1", "3", "Medium"}, {"2", "3", "Low"}, {"3", "3", "Lowest"},
	} {
		if got := serviceNowSeverityFromLevels(c[0], c[1]); got != c[2] {
			t.Errorf("impact=%s urgency=%s -> %s, want %s", c[0], c[1], got, c[2])
		}
	}
}

func TestServiceNowCreateBody_RejectsUnknownImpactOrUrgency(t *testing.T) {
	for _, key := range []string{"impact", "urgency"} {
		_, err := serviceNowCreateBody(models.Ticket{AdditionalFields: map[string]interface{}{key: "Critical"}})
		if err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=Critical must be rejected, got %v", key, err)
		}
	}
}

func TestServiceNowLevelCode_AcceptsJSONNumbersAndRejectsOtherTypes(t *testing.T) {
	if got, err := serviceNowLevelCode("impact", float64(2)); err != nil || got != "2" {
		t.Errorf("float64 2 -> %q, %v; want 2", got, err)
	}
	if got, err := serviceNowLevelCode("impact", map[string]interface{}{"id": float64(3)}); err != nil || got != "3" {
		t.Errorf("{id: 3} -> %q, %v; want 3", got, err)
	}
	if _, err := serviceNowLevelCode("impact", float64(2.5)); err == nil {
		t.Error("2.5 must be rejected")
	}
	if _, err := serviceNowLevelCode("impact", true); err == nil {
		t.Error("a bool must be rejected rather than ignored")
	}
	if got, err := serviceNowLevelCode("impact", nil); err != nil || got != "" {
		t.Errorf("nil -> %q, %v; want empty and no error", got, err)
	}
}

func TestCheckServiceNowJSONBody(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
		wantErr     bool
	}{
		{"json", "application/json;charset=UTF-8", `{"result":[]}`, false},
		{"html content type", "text/html; charset=utf-8", `{"result":[]}`, true},
		{"xml content type", "text/xml", `<response/>`, true},
		{"sso page with json content type", "application/json", "  \n<html><body>Login</body></html>", true},
		{"bom before html", "", "\xef\xbb\xbf<!DOCTYPE html>", true},
		{"bom before json", "application/json", "\xef\xbb\xbf{\"result\":[]}", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{Header: http.Header{"Content-Type": []string{tc.contentType}}}
			err := checkServiceNowJSONBody("snow test", resp, []byte(tc.body))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
