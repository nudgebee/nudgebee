package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"nudgebee/tickets-server/models"

	pagerduty "github.com/PagerDuty/go-pagerduty"
)

func TestNormalizePagerDutyUrgency(t *testing.T) {
	cases := map[string]string{
		"high":   "high",
		"High":   "high",
		"low":    "low",
		"Low":    "low",
		"0":      "low",
		"medium": "high", // PagerDuty has no medium — treated as high
		"":       "",     // empty defers to the service default
	}
	for in, want := range cases {
		if got := normalizePagerDutyUrgency(in); got != want {
			t.Errorf("normalizePagerDutyUrgency(%q) = %q, want %q", in, got, want)
		}
	}
}

const pdIncidentJSON = `{"incident": {
	"id": "Q1ABC",
	"title": "Checkout latency",
	"status": "triggered",
	"urgency": "high",
	"custom_fields": [{"name": "linked_jira", "display_name": "Linked Jira", "value": "OPS-42"}],
	"field_added_later": "kept"
}}`

func pdServer(t *testing.T, withCustomFields func(w http.ResponseWriter)) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI())
		if r.Header.Get("Authorization") != "Token token=pd-test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("include[]") == "custom_fields" {
			withCustomFields(w)
			return
		}
		_, _ = w.Write([]byte(pdIncidentJSON))
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestReadPagerDutyIncidentKeepsCustomFields(t *testing.T) {
	srv, seen := pdServer(t, func(w http.ResponseWriter) { _, _ = w.Write([]byte(pdIncidentJSON)) })
	client := pagerduty.NewClient("pd-test-token", pagerduty.WithAPIEndpoint(srv.URL))

	incident, full, err := readPagerDutyIncident(context.Background(), client, srv.URL, "Q1ABC")
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if got := strings.Join(*seen, ","); got != "/incidents/Q1ABC?include[]=custom_fields" {
		t.Errorf("requests = %s, want one read with the custom_fields include", got)
	}
	if incident.ID != "Q1ABC" || incident.Urgency != "high" {
		t.Errorf("typed incident = %+v", incident)
	}

	raw := pagerDutyRaw(incident, full)
	fields, _ := raw["custom_fields"].([]any)
	if len(fields) != 1 || fields[0].(map[string]any)["value"] != "OPS-42" {
		t.Errorf("raw custom_fields = %v, want the linked Jira value", raw["custom_fields"])
	}
	if raw["field_added_later"] != "kept" {
		t.Error("a key the SDK does not model must reach raw")
	}
	if raw["title"] != "Checkout latency" || raw["urgency"] != "high" {
		t.Errorf("keys the typed incident carried before must stay in raw, got %v", raw)
	}
}

func TestReadPagerDutyIncidentFallsBackWhenCustomFieldsAreRejected(t *testing.T) {
	srv, seen := pdServer(t, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error": {"message": "Invalid Input Provided"}}`))
	})
	client := pagerduty.NewClient("pd-test-token", pagerduty.WithAPIEndpoint(srv.URL))

	incident, full, err := readPagerDutyIncident(context.Background(), client, srv.URL, "Q1ABC")
	if err != nil {
		t.Fatalf("fallback read failed: %v", err)
	}
	if len(*seen) != 2 {
		t.Errorf("requests = %v, want the widened read then the plain one", *seen)
	}
	if incident.ID != "Q1ABC" || full != nil {
		t.Errorf("incident = %+v, full = %v; want the SDK read and no full body", incident, full)
	}
	if _, ok := pagerDutyRaw(incident, full)["title"]; !ok {
		t.Error("raw must still carry the typed incident after a fallback")
	}
}

func TestReadPagerDutyIncidentDoesNotRetryWhatCannotSucceed(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		srv, seen := pdServer(t, func(w http.ResponseWriter) { w.WriteHeader(status) })
		client := pagerduty.NewClient("pd-test-token", pagerduty.WithAPIEndpoint(srv.URL))

		_, _, err := readPagerDutyIncident(context.Background(), client, srv.URL, "Q1ABC")
		if err == nil || len(*seen) != 1 {
			t.Errorf("status %d: err = %v, requests = %v; want the error and no second request", status, err, *seen)
		}
	}

	srv, seen := pdServer(t, func(w http.ResponseWriter) { _, _ = w.Write([]byte(pdIncidentJSON)) })
	client := pagerduty.NewClient("pd-test-token", pagerduty.WithAPIEndpoint(srv.URL))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := readPagerDutyIncident(ctx, client, srv.URL, "Q1ABC"); err == nil || len(*seen) != 0 {
		t.Errorf("cancelled: err = %v, requests = %v; want the error and no request", err, *seen)
	}
}

// A deleted PagerDuty incident must be recognized as not-found via both read
// paths readPagerDutyIncident can return — Get() wraps this with
// ticket.ErrNotFound so the ticket-status sync job can skip it without
// counting toward its consecutive-failure abort guard.
func TestPagerDutyIsNotFound(t *testing.T) {
	notFoundSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(notFoundSrv.Close)
	client := pagerduty.NewClient("pd-test-token", pagerduty.WithAPIEndpoint(notFoundSrv.URL))

	// The custom-fields path's own status wrapper (pagerDutyStatusError).
	_, _, err := getPagerDutyIncidentWithCustomFields(context.Background(), client, notFoundSrv.URL, "Q1ABC")
	if !pagerDutyIsNotFound(err) {
		t.Errorf("getPagerDutyIncidentWithCustomFields 404: pagerDutyIsNotFound(%v) = false, want true", err)
	}

	// The SDK's own error type from the plain fallback read.
	_, err = client.GetIncidentWithContext(context.Background(), "Q1ABC")
	if !pagerDutyIsNotFound(err) {
		t.Errorf("GetIncidentWithContext 404: pagerDutyIsNotFound(%v) = false, want true", err)
	}

	if pagerDutyIsNotFound(errors.New("boom")) {
		t.Error("pagerDutyIsNotFound(generic error) = true, want false")
	}
}

// pdListHandler serves key ("services" or "users") as a PagerDuty list of total
// rows, honoring limit and offset the way the API does. It answers 500 at
// failAtOffset (-1 never fails) and counts requests.
func pdListHandler(key string, total, failAtOffset int, requests *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit == 0 {
			limit = 25
		}
		if offset == failAtOffset {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		rows := []map[string]string{}
		for i := offset; i < min(offset+limit, total); i++ {
			rows = append(rows, map[string]string{"id": fmt.Sprintf("P%d", i), "name": fmt.Sprintf("row %d", i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{key: rows, "limit": limit, "offset": offset, "more": offset+limit < total})
	}
}

func pdListClient(t *testing.T, mux *http.ServeMux) *pagerduty.Client {
	t.Helper()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return pagerduty.NewClient("pd-test-token", pagerduty.WithAPIEndpoint(srv.URL))
}

func TestListPagerDutyServices_ReadsEveryPage(t *testing.T) {
	var requests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/services", pdListHandler("services", 230, -1, &requests))

	services, err := ListPagerDutyServices(context.Background(), pdListClient(t, mux))
	if err != nil {
		t.Fatalf("ListPagerDutyServices() error = %v", err)
	}
	if len(services) != 230 || services[229].ID != "P229" {
		t.Fatalf("got %d services, want all 230 in order", len(services))
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("requests = %d, want 3 pages of 100", got)
	}
}

func TestListPagerDutyServices_MidPagingFailureReturnsNoRows(t *testing.T) {
	var requests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/services", pdListHandler("services", 230, 100, &requests))

	services, err := ListPagerDutyServices(context.Background(), pdListClient(t, mux))
	if err == nil {
		t.Fatal("expected an error when page 2 fails")
	}
	if services != nil {
		t.Errorf("got %d services, want none: a partial list must not reach the caller", len(services))
	}
}

// A response that claims more rows forever must stop at the page cap and fail,
// not return what it has as if complete.
func TestListPagerDutyServices_StopsAtPageCap(t *testing.T) {
	var requests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/services", func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"services":[{"id":"P1","name":"same row"}],"limit":100,"offset":0,"more":true}`))
	})

	if _, err := ListPagerDutyServices(context.Background(), pdListClient(t, mux)); err == nil {
		t.Fatal("expected an error when more stays true past the cap")
	}
	if got := requests.Load(); got != pagerDutyMaxPages {
		t.Errorf("requests = %d, want the cap of %d", got, pagerDutyMaxPages)
	}
}

// An empty page that still claims more rows is a bad response, not the end of
// the list: the rows so far are not complete, and asking again cannot help.
func TestListPagerDutyServices_EmptyPageClaimingMoreFails(t *testing.T) {
	var requests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/services", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Query().Get("offset") == "" {
			_, _ = w.Write([]byte(`{"services":[{"id":"P1","name":"row"}],"limit":100,"offset":0,"more":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"services":[],"limit":100,"offset":1,"more":true}`))
	})

	services, err := ListPagerDutyServices(context.Background(), pdListClient(t, mux))
	if err == nil {
		t.Fatalf("expected an error, got %d services as if complete", len(services))
	}
	if services != nil {
		t.Errorf("got %d services, want none: a partial list must not reach the caller", len(services))
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("requests = %d, want 2: the empty page must stop the walk", got)
	}
}

func TestPagerDutyCreateMeta_ListsEveryUserAndService(t *testing.T) {
	var users, services atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/users", pdListHandler("users", 130, -1, &users))
	mux.HandleFunc("/services", pdListHandler("services", 230, -1, &services))

	meta, err := pagerDutyCreateMeta(context.Background(), pdListClient(t, mux))
	if err != nil {
		t.Fatalf("pagerDutyCreateMeta() error = %v", err)
	}
	fields := meta.(map[string]interface{})["data"].([]Template)[0].Fields
	if got := len(fields["assignee"].AllowedValues); got != 130 {
		t.Errorf("assignee options = %d, want 130", got)
	}
	if got := len(fields["service"].AllowedValues); got != 230 {
		t.Errorf("service options = %d, want 230", got)
	}
}

func TestPagerDutyCreateMeta_MidPagingFailureFailsTheCall(t *testing.T) {
	cases := map[string]struct{ usersFailAt, servicesFailAt int }{
		"users":    {usersFailAt: 100, servicesFailAt: -1},
		"services": {usersFailAt: -1, servicesFailAt: 100},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/users", pdListHandler("users", 130, tc.usersFailAt, &requests))
			mux.HandleFunc("/services", pdListHandler("services", 230, tc.servicesFailAt, &requests))

			if meta, err := pagerDutyCreateMeta(context.Background(), pdListClient(t, mux)); err == nil {
				t.Fatalf("expected an error, got meta %#v", meta)
			}
		})
	}
}

func TestListPagerDutyIncidents_ReportsMore(t *testing.T) {
	for _, more := range []bool{true, false} {
		t.Run(strconv.FormatBool(more), func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/incidents", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"incidents": []map[string]string{{"id": "Q1"}}, "more": more})
			})

			res, err := listPagerDutyIncidents(context.Background(), pdListClient(t, mux), models.ListParams{Limit: 1})
			if err != nil {
				t.Fatalf("listPagerDutyIncidents() error = %v", err)
			}
			if res.HasMore != more {
				t.Errorf("HasMore = %v, want %v", res.HasMore, more)
			}
		})
	}
}
