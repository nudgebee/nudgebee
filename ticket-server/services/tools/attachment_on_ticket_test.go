package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/tickets-server/models"
	"nudgebee/tickets-server/services/ticket"

	jira "github.com/andygrunwald/go-jira"
	"github.com/gin-gonic/gin"
)

// Jira downloads an attachment by id alone; one that is not on the issue named
// is refused before any download.
func TestJiraAttachmentMustBeOnTheIssue(t *testing.T) {
	downloads := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/rest/api/2/issue/PROJ-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"key":"PROJ-1","fields":{"attachment":[{"id":"10033","filename":"a.png"}]}}`)
		case strings.HasPrefix(r.URL.Path, "/secure/attachment/"):
			downloads++
			w.Header().Set("Content-Type", "image/png")
			_, _ = fmt.Fprint(w, "png-bytes")
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	jc, err := jira.NewClient(ts.Client(), ts.URL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	contentType, body, err := downloadJiraIssueAttachment(context.Background(), jc, "PROJ-1", "10033")
	if err != nil {
		t.Fatalf("attachment on the issue: %v", err)
	}
	data, _ := io.ReadAll(body)
	_ = body.Close()
	if contentType != "image/png" || string(data) != "png-bytes" {
		t.Fatalf("got %q %q", contentType, data)
	}

	if _, _, err := downloadJiraIssueAttachment(context.Background(), jc, "PROJ-1", "20077"); !errors.Is(err, ticket.ErrAttachmentNotOnTicket) {
		t.Fatalf("attachment of another issue: err = %v, want ErrAttachmentNotOnTicket", err)
	}
	if downloads != 1 {
		t.Fatalf("downloads = %d, want 1: an attachment not on the issue must never be fetched", downloads)
	}
}

// ServiceNow serves /attachment/{sys_id}/file for any attachment of the
// instance; one that is not on the incident named is refused before any fetch.
func TestServiceNowAttachmentMustBeOnTheIncident(t *testing.T) {
	var fileFetches []string
	var attachmentQuery string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/file"):
			fileFetches = append(fileFetches, r.URL.Path)
			w.Header().Set("Content-Type", "image/png;charset=UTF-8")
			_, _ = fmt.Fprint(w, "png-bytes")
		case strings.Contains(r.URL.Path, "sys_attachment"):
			attachmentQuery = r.URL.Query().Get("sysparm_query")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"result":[{"sys_id":"att-on-incident","file_name":"a.png","content_type":"image/png"}]}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"result":[{"sys_id":"inc-sys-id","number":"INC0010001"}]}`)
		}
	}))
	defer stub.Close()

	svc := &ServiceNowService{}
	cfg := models.TicketConfigurations{URL: stub.URL, Username: "u", Password: "p"}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	contentType, body, err := svc.GetAttachment(ctx, cfg, "INC0010001", "att-on-incident")
	if err != nil {
		t.Fatalf("attachment on the incident: %v", err)
	}
	_ = body.Close()
	if contentType != "image/png" {
		t.Fatalf("content type = %q", contentType)
	}
	if !strings.Contains(attachmentQuery, "table_sys_id=inc-sys-id") {
		t.Fatalf("attachment list query = %q, want the incident's sys_id", attachmentQuery)
	}

	if _, _, err := svc.GetAttachment(ctx, cfg, "INC0010001", "att-of-another-incident"); !errors.Is(err, ticket.ErrAttachmentNotOnTicket) {
		t.Fatalf("attachment of another incident: err = %v, want ErrAttachmentNotOnTicket", err)
	}
	if len(fileFetches) != 1 {
		t.Fatalf("file fetches = %v, want only the incident's own attachment", fileFetches)
	}
}
