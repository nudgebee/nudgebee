package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/services/k8s_upgrade"
	"nudgebee/services/security"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

func TestAuthorizeUpgradeAccountDeniesForeignAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// A tenant admin of t1 holds no access to an account outside t1's account list.
	sc := security.NewSecurityContextForTenantAdmin("t1")
	ctx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)

	for _, access := range []security.SecurityAccessType{security.SecurityAccessTypeRead, security.SecurityAccessTypeUpdate} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		if authorizeUpgradeAccount(ctx, c, "foreign-account", access) {
			t.Fatalf("access %v to a foreign account was allowed", access)
		}
		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", w.Code)
		}
	}
}

func TestAuthorizeUpgradeAccountFailsClosedWithoutContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, ctx := range map[string]*security.RequestContext{
		"nil request context":  nil,
		"nil security context": security.NewRequestContext(context.Background(), nil, nil, nil, nil),
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		if authorizeUpgradeAccount(ctx, c, "any-account", security.SecurityAccessTypeRead) {
			t.Fatalf("%s: access was allowed", name)
		}
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: status = %d, want 403", name, w.Code)
		}
	}
}

func TestUpgradeErrorMapsNotFoundTo404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	upgradeError(c, errors.Join(errors.New("task x"), k8s_upgrade.ErrNotFound))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}

	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	upgradeError(c, errors.New("boom"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}

	w = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(w)
	upgradeError(c, fmt.Errorf("load plan: %w", &pq.Error{Code: "57014"}))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if body := w.Body.String(); strings.Contains(body, "57014") || !strings.Contains(body, "upgrade plan request failed") {
		t.Fatalf("body = %s, want the generic message only", body)
	}
}
