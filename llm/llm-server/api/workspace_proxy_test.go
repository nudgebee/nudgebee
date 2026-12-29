package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/audit"
	"nudgebee/llm/cloud"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	core "nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Cross-account access is on, as for a tenant with no flag row.
func init() {
	common.StubCrossAccountReader(func(string) (bool, error) { return true, nil })
}

func TestAuthorizeWorkspaceRequest(t *testing.T) {
	// Setup config
	config.Config.LlmServerJwtSecret = "test-secret"

	// Mock DB cache
	security.SetTenantIdCacheForTest("acc1", "tenant1")
	security.SetTenantIdCacheForTest("acc2", "tenant1")

	tests := []struct {
		name               string
		token              string
		requestedAccountId string
		setupToken         func() string
		expectedError      string
	}{
		{
			name:               "Missing Token",
			token:              "",
			requestedAccountId: "acc1",
			expectedError:      "missing authentication token",
		},
		{
			name:               "Invalid Token",
			token:              "invalid.token.string",
			requestedAccountId: "acc1",
			expectedError:      "invalid or expired token",
		},
		{
			// A pod's own token, as issued before it became random bytes:
			// valid signature, right account, but never accepted.
			name: "Pod Token Refused",
			setupToken: func() string {
				claims := workspace.WorkspaceTokenClaims{
					AccountId: "acc1",
					TenantId:  "tenant1",
					RegisteredClaims: jwt.RegisteredClaims{
						Audience:  jwt.ClaimStrings{workspace.AudienceWorkspacePod},
						ExpiresAt: jwt.NewNumericDate(time.Now().Add(1 * time.Hour)),
					},
				}
				token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
				s, _ := token.SignedString([]byte(config.Config.LlmServerJwtSecret))
				return s
			},
			requestedAccountId: "acc1",
			expectedError:      "workspace pod tokens are not accepted",
		},
		{
			name:               "Random Pod Token",
			token:              "6f1c2a9d0b7e4c3f8a5d2e1b0c9f8e7d6a5b4c3d2e1f0a9b8c7d6e5f4a3b2c1d",
			requestedAccountId: "acc1",
			expectedError:      "invalid or expired token",
		},
		{
			name: "Wrong Account ID",
			setupToken: func() string {
				claims := workspace.WorkspaceTokenClaims{
					AccountId: "acc2", // Different account
					TenantId:  "tenant1",
					Grants:    &security.WorkspaceGrants{UserId: "u1", Roles: []string{security.AUTH_TENANT_ADMIN_ROLE}},
					RegisteredClaims: jwt.RegisteredClaims{
						Audience:  jwt.ClaimStrings{workspace.AudienceWorkspaceExecute},
						ExpiresAt: jwt.NewNumericDate(time.Now().Add(1 * time.Hour)),
					},
				}
				token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
				s, _ := token.SignedString([]byte(config.Config.LlmServerJwtSecret))
				return s
			},
			requestedAccountId: "acc1",
			expectedError:      "token does not match account",
		},
		{
			name: "Wrong Tenant ID",
			setupToken: func() string {
				claims := workspace.WorkspaceTokenClaims{
					AccountId: "acc1",
					TenantId:  "wrong-tenant",
					Grants:    &security.WorkspaceGrants{UserId: "u1", Roles: []string{security.AUTH_TENANT_ADMIN_ROLE}},
					RegisteredClaims: jwt.RegisteredClaims{
						Audience:  jwt.ClaimStrings{workspace.AudienceWorkspaceExecute},
						ExpiresAt: jwt.NewNumericDate(time.Now().Add(1 * time.Hour)),
					},
				}
				token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
				s, _ := token.SignedString([]byte(config.Config.LlmServerJwtSecret))
				return s
			},
			requestedAccountId: "acc1",
			expectedError:      "token does not match tenant",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)

			token := tt.token
			if tt.setupToken != nil {
				token = tt.setupToken()
			}

			if token != "" {
				c.Request = httptest.NewRequest("GET", "/", nil)
				c.Request.Header.Set("X-Workspace-Token", token)
			} else {
				c.Request = httptest.NewRequest("GET", "/", nil)
			}

			_, err := authorizeWorkspaceRequest(c, tt.requestedAccountId, nil, nil)

			if tt.expectedError != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// errReader satisfies io.Reader and always returns a configured error. Used
// to exercise the Read-failure branch in readWorkspaceFileForDownload.
type errReader struct{ err error }

func (e errReader) Read(_ []byte) (int, error) { return 0, e.err }

func TestReadWorkspaceFileForDownload(t *testing.T) {
	t.Run("happy path — valid UTF-8 text passes through", func(t *testing.T) {
		src := strings.NewReader("hello, world\nline two\n")
		content, status, errMsg := readWorkspaceFileForDownload(src, 1024)
		assert.Equal(t, http.StatusOK, status)
		assert.Empty(t, errMsg)
		assert.Equal(t, "hello, world\nline two\n", content)
	})

	t.Run("exactly at the limit — accepted", func(t *testing.T) {
		// 16 bytes of content, 16-byte cap.
		src := strings.NewReader("0123456789abcdef")
		content, status, errMsg := readWorkspaceFileForDownload(src, 16)
		assert.Equal(t, http.StatusOK, status)
		assert.Empty(t, errMsg)
		assert.Equal(t, "0123456789abcdef", content)
	})

	t.Run("one byte over the limit — 413", func(t *testing.T) {
		src := strings.NewReader("0123456789abcdefX")
		content, status, errMsg := readWorkspaceFileForDownload(src, 16)
		assert.Equal(t, http.StatusRequestEntityTooLarge, status)
		assert.Contains(t, errMsg, "16-byte download limit")
		assert.Empty(t, content)
	})

	t.Run("binary / invalid UTF-8 — 415", func(t *testing.T) {
		// 0xff 0xfe is not a valid UTF-8 start byte sequence.
		src := bytes.NewReader([]byte{0x48, 0x69, 0xff, 0xfe, 0x0a})
		content, status, errMsg := readWorkspaceFileForDownload(src, 1024)
		assert.Equal(t, http.StatusUnsupportedMediaType, status)
		assert.Contains(t, errMsg, "UTF-8")
		assert.Empty(t, content)
	})

	t.Run("reader error surfaces as 500", func(t *testing.T) {
		content, status, errMsg := readWorkspaceFileForDownload(errReader{err: errors.New("disk exploded")}, 1024)
		assert.Equal(t, http.StatusInternalServerError, status)
		assert.Contains(t, errMsg, "disk exploded")
		assert.Empty(t, content)
	})

	t.Run("empty file is valid text", func(t *testing.T) {
		src := strings.NewReader("")
		content, status, errMsg := readWorkspaceFileForDownload(src, 1024)
		assert.Equal(t, http.StatusOK, status)
		assert.Empty(t, errMsg)
		assert.Equal(t, "", content)
	})
}

func TestWorkspaceFileMaxDownloadBytes(t *testing.T) {
	t.Run("falls back to 5 MiB when config is zero", func(t *testing.T) {
		orig := config.Config.LlmServerWorkspaceFileMaxDownloadBytes
		defer func() { config.Config.LlmServerWorkspaceFileMaxDownloadBytes = orig }()

		config.Config.LlmServerWorkspaceFileMaxDownloadBytes = 0
		assert.Equal(t, int64(5*1024*1024), workspaceFileMaxDownloadBytes())

		config.Config.LlmServerWorkspaceFileMaxDownloadBytes = -1
		assert.Equal(t, int64(5*1024*1024), workspaceFileMaxDownloadBytes())
	})

	t.Run("honors positive config value", func(t *testing.T) {
		orig := config.Config.LlmServerWorkspaceFileMaxDownloadBytes
		defer func() { config.Config.LlmServerWorkspaceFileMaxDownloadBytes = orig }()

		config.Config.LlmServerWorkspaceFileMaxDownloadBytes = 1024
		assert.Equal(t, int64(1024), workspaceFileMaxDownloadBytes())
	})
}

// fakeWorkspaceManager lets tests inject controllable ReadFileStream behavior
// without standing up the full workspace package. All other methods are
// unused; leaving them unimplemented would require a trivially long struct,
// so we embed an interface with nil methods via assertion only at the one
// call site we actually exercise.
type fakeWorkspaceManager struct {
	workspace.WorkspaceManager // embed so unused methods are nil / panic if touched
	readFileStream             func(accountId, conversationId, path string) (io.ReadCloser, error)
}

func (f *fakeWorkspaceManager) ReadFileStream(_ *security.RequestContext, accountId, conversationId, path string) (io.ReadCloser, error) {
	return f.readFileStream(accountId, conversationId, path)
}

type nopCloser struct{ io.Reader }

func (nopCloser) Close() error { return nil }

func TestHandleWorkspaceGetFileWithPayload(t *testing.T) {
	// Restore the factory var after the test run.
	origFactory := newWorkspaceManager
	defer func() { newWorkspaceManager = origFactory }()

	origLimit := config.Config.LlmServerWorkspaceFileMaxDownloadBytes
	defer func() { config.Config.LlmServerWorkspaceFileMaxDownloadBytes = origLimit }()
	config.Config.LlmServerWorkspaceFileMaxDownloadBytes = 32 // tiny, for overrun test

	ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), slog.Default(), nil, nil)
	payload := map[string]any{
		"account_id":      "acc1",
		"path":            "logs/report.txt",
		"conversation_id": "conv1",
	}

	t.Run("200 returns file body as JSON string", func(t *testing.T) {
		newWorkspaceManager = func() workspace.WorkspaceManager {
			return &fakeWorkspaceManager{
				readFileStream: func(accountId, conversationId, path string) (io.ReadCloser, error) {
					assert.Equal(t, "acc1", accountId)
					assert.Equal(t, "conv1", conversationId)
					assert.Equal(t, "logs/report.txt", path)
					return nopCloser{strings.NewReader("hello world")}, nil
				},
			}
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/", nil)

		handleWorkspaceGetFileWithPayload(c, payload, ctx)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, `"hello world"`, strings.TrimSpace(w.Body.String()))
	})

	t.Run("413 when file exceeds the configured cap", func(t *testing.T) {
		newWorkspaceManager = func() workspace.WorkspaceManager {
			return &fakeWorkspaceManager{
				readFileStream: func(_, _, _ string) (io.ReadCloser, error) {
					// 33 bytes vs a 32-byte cap
					return nopCloser{strings.NewReader(strings.Repeat("x", 33))}, nil
				},
			}
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/", nil)

		handleWorkspaceGetFileWithPayload(c, payload, ctx)

		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
		assert.Contains(t, w.Body.String(), "download limit")
	})

	t.Run("415 when file is not valid UTF-8", func(t *testing.T) {
		newWorkspaceManager = func() workspace.WorkspaceManager {
			return &fakeWorkspaceManager{
				readFileStream: func(_, _, _ string) (io.ReadCloser, error) {
					return nopCloser{bytes.NewReader([]byte{0xff, 0xfe, 0x00})}, nil
				},
			}
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/", nil)

		handleWorkspaceGetFileWithPayload(c, payload, ctx)

		assert.Equal(t, http.StatusUnsupportedMediaType, w.Code)
		assert.Contains(t, w.Body.String(), "UTF-8")
	})

	t.Run("404 when workspace manager reports not found", func(t *testing.T) {
		newWorkspaceManager = func() workspace.WorkspaceManager {
			return &fakeWorkspaceManager{
				readFileStream: func(_, _, _ string) (io.ReadCloser, error) {
					return nil, errors.New("file not found: logs/report.txt")
				},
			}
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/", nil)

		handleWorkspaceGetFileWithPayload(c, payload, ctx)

		assert.Equal(t, http.StatusNotFound, w.Code)
		assert.Contains(t, w.Body.String(), "File not found")
	})

	t.Run("500 when workspace manager reports a generic error", func(t *testing.T) {
		newWorkspaceManager = func() workspace.WorkspaceManager {
			return &fakeWorkspaceManager{
				readFileStream: func(_, _, _ string) (io.ReadCloser, error) {
					return nil, errors.New("relay unavailable")
				},
			}
		}

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/", nil)

		handleWorkspaceGetFileWithPayload(c, payload, ctx)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, w.Body.String(), "relay unavailable")
	})
}

func TestWorkspaceRelayTargetPreservesWorkspaceIdentity(t *testing.T) {
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "original-aws", ConversationId: "original-conversation", ToolConfig: core.ToolConfig{Name: "selected-cluster", Values: []core.ToolConfigValue{{Name: "id", Value: "target-k8s"}}}}
	target, err := workspaceRelayTarget(ctx, tools.RelayJobKubectl, "selected-cluster", "kubectl get pods")
	require.NoError(t, err)
	require.Equal(t, "target-k8s", target)
	require.Equal(t, "original-aws", ctx.AccountId)
	require.Equal(t, "original-conversation", ctx.ConversationId)
	_, err = workspaceRelayTarget(ctx, tools.RelayJobKubectl, "stale-selection", "kubectl get pods")
	require.Error(t, err)
	ctx.Ctx = security.NewRequestContextForTenantAccountAdmin("tenant", "user", []string{"original-aws"})
	_, err = workspaceRelayTarget(ctx, tools.RelayJobKubectl, "selected-cluster", "kubectl get pods")
	require.ErrorContains(t, err, "access denied")

	// Read-only user attempting a write command is denied
	var readOnlySc security.SecurityContext
	_ = json.Unmarshal([]byte(`{
		"RoleNames": ["account_admin_readonly"],
		"ScopedEntityIds": {
			"account_admin_readonly": ["target-k8s"]
		}
	}`), &readOnlySc)
	ctx.Ctx = security.NewRequestContext(context.Background(), &readOnlySc, slog.Default(), nil, nil)
	_, err = workspaceRelayTarget(ctx, tools.RelayJobKubectl, "selected-cluster", "kubectl delete pod foo")
	require.ErrorContains(t, err, "access denied")
}

func TestWorkspaceRelayTargetWriteAuthorization(t *testing.T) {
	var readOnlySc security.SecurityContext
	_ = json.Unmarshal([]byte(`{
		"TenantId": "t1",
		"UserId": "u1",
		"AccountIds": ["target-k8s"],
		"Roles": ["account_admin_readonly"],
		"ScopedEntityIds": {
			"account_admin_readonly": ["target-k8s"]
		}
	}`), &readOnlySc)
	readOnlyCtx := core.NbToolContext{
		Ctx:            security.NewRequestContext(context.Background(), &readOnlySc, slog.Default(), nil, nil),
		AccountId:      "workspace-acct",
		ConversationId: "conv-1",
		ToolConfig: core.ToolConfig{
			Name:   "selected-cluster",
			Values: []core.ToolConfigValue{{Name: "id", Value: "target-k8s"}},
		},
	}

	// Read commands allowed for read-only user
	for _, readCmd := range []string{
		"kubectl get pods -A",
		"kubectl describe pod api-1",
		"kubectl logs api-1 --tail 100",
		"kubectl rollout status deployment/api",
		"kubectl auth can-i get pods",
	} {
		target, err := workspaceRelayTarget(readOnlyCtx, tools.RelayJobKubectl, "selected-cluster", readCmd)
		require.NoError(t, err, readCmd)
		require.Equal(t, "target-k8s", target, readCmd)
	}

	// Mutating commands denied for read-only user
	for _, writeCmd := range []string{
		"kubectl delete pod api-1",
		"kubectl apply -f deployment.yaml",
		"kubectl scale deployment api --replicas=3",
		"kubectl patch deployment api -p '{}'",
		"kubectl rollout restart deployment/api",
	} {
		_, err := workspaceRelayTarget(readOnlyCtx, tools.RelayJobKubectl, "selected-cluster", writeCmd)
		require.ErrorContains(t, err, "access denied", writeCmd)
	}

	for _, readCmd := range []string{"helm 'list' '-A'", "helm 'status' 'api'"} {
		target, err := workspaceRelayTarget(readOnlyCtx, tools.RelayJobHelm, "selected-cluster", readCmd)
		require.NoError(t, err, readCmd)
		require.Equal(t, "target-k8s", target)
	}
	for _, writeCmd := range []string{"helm 'install' 'api' './chart'", "helm 'upgrade' 'api' './chart'", "helm 'uninstall' 'api'"} {
		_, err := workspaceRelayTarget(readOnlyCtx, tools.RelayJobHelm, "selected-cluster", writeCmd)
		require.ErrorContains(t, err, "access denied", writeCmd)
	}

	// Mutating commands allowed for write user
	var writeSc security.SecurityContext
	_ = json.Unmarshal([]byte(`{
		"TenantId": "t1",
		"UserId": "u1",
		"AccountIds": ["target-k8s"],
		"Roles": ["account_admin"],
		"ScopedEntityIds": {
			"account_admin": ["target-k8s"]
		}
	}`), &writeSc)
	writeCtx := core.NbToolContext{
		Ctx:            security.NewRequestContext(context.Background(), &writeSc, slog.Default(), nil, nil),
		AccountId:      "workspace-acct",
		ConversationId: "conv-1",
		ToolConfig: core.ToolConfig{
			Name:   "selected-cluster",
			Values: []core.ToolConfigValue{{Name: "id", Value: "target-k8s"}},
		},
	}
	for _, writeCmd := range []string{
		"kubectl delete pod api-1",
		"kubectl apply -f deployment.yaml",
		"kubectl scale deployment api --replicas=3",
	} {
		target, err := workspaceRelayTarget(writeCtx, tools.RelayJobKubectl, "selected-cluster", writeCmd)
		require.NoError(t, err, writeCmd)
		require.Equal(t, "target-k8s", target, writeCmd)
	}

	// Nil context or nil security context fails safely without panicking
	nilCtx := core.NbToolContext{
		Ctx:        nil,
		AccountId:  "workspace-acct",
		ToolConfig: core.ToolConfig{Name: "selected-cluster", Values: []core.ToolConfigValue{{Name: "id", Value: "target-k8s"}}},
	}
	_, err := workspaceRelayTarget(nilCtx, tools.RelayJobKubectl, "selected-cluster", "kubectl get pods")
	require.ErrorContains(t, err, "access denied")

	nilScCtx := core.NbToolContext{
		Ctx:        security.NewRequestContext(context.Background(), nil, slog.Default(), nil, nil),
		AccountId:  "workspace-acct",
		ToolConfig: core.ToolConfig{Name: "selected-cluster", Values: []core.ToolConfigValue{{Name: "id", Value: "target-k8s"}}},
	}
	_, err = workspaceRelayTarget(nilScCtx, tools.RelayJobKubectl, "selected-cluster", "kubectl get pods")
	require.ErrorContains(t, err, "access denied")
}

func stubTenantAccounts(t *testing.T, accounts ...string) {
	t.Helper()
	orig := security.WorkspaceTenantAccounts
	security.WorkspaceTenantAccounts = func(string) ([]string, error) { return accounts, nil }
	t.Cleanup(func() { security.WorkspaceTenantAccounts = orig })
}

func workspaceTokenRequest(token string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workspace/execute", nil)
	c.Request.Header.Set("X-Workspace-Token", token)
	return c
}

func TestWorkspaceTokenBindsCrossClusterTarget(t *testing.T) {
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("bound-workspace", "bound-tenant")
	stubTenantAccounts(t, "bound-workspace", "selected-target")
	token, err := workspace.ExecutionToken(security.NewRequestContextForTenantAccountAdmin("bound-tenant", "user", []string{"bound-workspace", "selected-target"}), "bound-workspace", "selected-target", "", time.Minute)
	require.NoError(t, err)
	c := workspaceTokenRequest(token)
	_, err = authorizeWorkspaceRequest(c, "bound-workspace", nil, nil)
	require.NoError(t, err)
	allowed, ok := c.Get("workspace_allowed_target")
	require.True(t, ok)
	require.Equal(t, "selected-target", allowed)
	_, err = authorizeWorkspaceRequest(c, "selected-target", nil, nil)
	require.Error(t, err)
	_, err = workspace.ExecutionToken(security.NewRequestContextForTenantAccountAdmin("bound-tenant", "user", []string{"bound-workspace"}), "bound-workspace", "selected-target", "", time.Minute)
	require.Error(t, err)
}

// A command's token names its conversation, and the targets the command
// reaches are recorded against it; a token with no conversation records none.
func TestWorkspaceTokenRecordsTargetsForItsConversation(t *testing.T) {
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("conv-workspace", "conv-tenant")
	stubTenantAccounts(t, "conv-workspace", "conv-target")
	restore := recordConversationTarget
	t.Cleanup(func() { recordConversationTarget = restore })
	var recorded []string
	recordConversationTarget = func(conversationID, kind, targetID, via string) error {
		recorded = append(recorded, strings.Join([]string{conversationID, kind, targetID, via}, " "))
		return nil
	}
	user := security.NewRequestContextForTenantAccountAdmin("conv-tenant", "user", []string{"conv-workspace", "conv-target"})

	token, err := workspace.ExecutionToken(user, "conv-workspace", "conv-target", "conv-1", time.Minute)
	require.NoError(t, err)
	c := workspaceTokenRequest(token)
	_, err = authorizeWorkspaceRequest(c, "conv-workspace", nil, nil)
	require.NoError(t, err)
	require.NoError(t, recordWorkspaceTarget(c, tools.ConversationTargetAccount, "conv-target"))
	require.Equal(t, []string{"conv-1 account conv-target workspace"}, recorded)

	recorded = nil
	token, err = workspace.ExecutionToken(user, "conv-workspace", "", "", time.Minute)
	require.NoError(t, err)
	c = workspaceTokenRequest(token)
	_, err = authorizeWorkspaceRequest(c, "conv-workspace", nil, nil)
	require.NoError(t, err)
	require.NoError(t, recordWorkspaceTarget(c, tools.ConversationTargetAccount, "conv-workspace"))
	require.Equal(t, []string{" account conv-workspace workspace"}, recorded, "no conversation: RecordConversationTarget skips it")
}

func TestWorkspaceExecutionTokenWithoutTargetUsesSignedUserGrants(t *testing.T) {
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("grant-workspace", "grant-tenant")
	stubTenantAccounts(t, "grant-workspace", "grant-target")
	token, err := workspace.ExecutionToken(security.NewRequestContextForTenantAccountAdmin("grant-tenant", "user", []string{"grant-workspace", "grant-target"}), "grant-workspace", "", "", time.Minute)
	require.NoError(t, err)
	c := workspaceTokenRequest(token)
	ctx, err := authorizeWorkspaceRequest(c, "grant-workspace", nil, nil)
	require.NoError(t, err)
	_, bound := c.Get("workspace_allowed_target")
	require.False(t, bound)
	require.True(t, ctx.GetSecurityContext().HasAccountAccess("grant-target", security.SecurityAccessTypeRead))
}

func TestWorkspaceExecutionTokensKeepConcurrentUsersIsolated(t *testing.T) {
	const workspaceAccount = "isolation-workspace"
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest(workspaceAccount, "isolation-tenant")
	stubTenantAccounts(t, workspaceAccount, "cluster-a", "cluster-b")
	tools.StubTenantClusters(t, "isolation-tenant", []core.ToolConfig{
		{Name: "shared", Values: []core.ToolConfigValue{{Name: "id", Value: workspaceAccount}}},
		{Name: "only-a", Values: []core.ToolConfigValue{{Name: "id", Value: "cluster-a"}}},
		{Name: "only-b", Values: []core.ToolConfigValue{{Name: "id", Value: "cluster-b"}}},
	})

	for _, tc := range []struct {
		user    string
		account string
		visible string
		hidden  string
	}{
		{user: "user-a", account: "cluster-a", visible: "only-a", hidden: "only-b"},
		{user: "user-b", account: "cluster-b", visible: "only-b", hidden: "only-a"},
	} {
		t.Run(tc.user, func(t *testing.T) {
			caller := security.NewRequestContextForTenantAccountAdmin("isolation-tenant", tc.user, []string{workspaceAccount, tc.account})
			token, err := workspace.ExecutionToken(caller, workspaceAccount, "", "", time.Minute)
			require.NoError(t, err)
			ctx, err := authorizeWorkspaceRequest(workspaceTokenRequest(token), workspaceAccount, nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.user, ctx.GetSecurityContext().GetUserId())

			result, handled, err := virtualKubectlConfig(ctx, WorkspaceExecuteRequest{
				AccountId: workspaceAccount,
				Command:   "kubectl config get-contexts -o name",
			}, "shared")
			require.NoError(t, err)
			require.True(t, handled)
			require.Contains(t, result, tc.visible)
			require.NotContains(t, result, tc.hidden)
		})
	}
}

// An execution token authorizes the shim call as the user who ran the command:
// a read-only user can read the cluster through the shim but not write to it.
func TestExecutionTokenAuthorizesAsTheUser(t *testing.T) {
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("ws-acct", "t1")
	stubTenantAccounts(t, "ws-acct")
	var readOnly security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"t1","UserId":"u1","AccountIds":["ws-acct"],"Roles":["account_admin_readonly"],"ScopedEntityIds":{"account_admin_readonly":["ws-acct"]}}`), &readOnly))
	token, err := workspace.ExecutionToken(security.NewRequestContext(context.Background(), &readOnly, slog.Default(), nil, nil), "ws-acct", "", "", time.Minute)
	require.NoError(t, err)

	c := workspaceTokenRequest(token)
	ctx, err := authorizeWorkspaceRequest(c, "ws-acct", nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "u1", ctx.GetSecurityContext().GetUserId())
	assert.False(t, ctx.GetSecurityContext().IsTenantAdmin())

	toolCtx := core.NbToolContext{Ctx: ctx, AccountId: "ws-acct"}
	target, err := workspaceRelayTarget(toolCtx, tools.RelayJobKubectl, "", "kubectl get pods")
	require.NoError(t, err)
	assert.Equal(t, "ws-acct", target)
	_, err = workspaceRelayTarget(toolCtx, tools.RelayJobKubectl, "", "kubectl delete pod api-1")
	require.ErrorContains(t, err, "access denied")
}

// A user whose only access is a custom-role grant to run AI on the account
// (no built-in account role) could run Nubi before execution tokens existed
// and must still be able to.
func TestExecutionTokenAdmitsCustomRoleGrant(t *testing.T) {
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("ws-acct", "t1")
	stubTenantAccounts(t, "ws-acct", "other-acct")
	var customOnly security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"t1","UserId":"u1","AccountIds":["ws-acct","other-acct"],"ScopedCustomPermissions":{"ws-acct":{"ai_misc:Execute":true}}}`), &customOnly))
	token, err := workspace.ExecutionToken(security.NewRequestContext(context.Background(), &customOnly, slog.Default(), nil, nil), "ws-acct", "", "", time.Minute)
	require.NoError(t, err)
	ctx, err := authorizeWorkspaceRequest(workspaceTokenRequest(token), "ws-acct", nil, nil)
	require.NoError(t, err)

	toolCtx := core.NbToolContext{Ctx: ctx, AccountId: "ws-acct"}
	_, err = workspaceRelayTarget(toolCtx, tools.RelayJobKubectl, "", "kubectl get pods")
	require.NoError(t, err)
	_, err = workspaceRelayTarget(toolCtx, tools.RelayJobKubectl, "", "kubectl rollout restart deployment/api")
	require.NoError(t, err, "the grant that admits running Nubi also admits its writes, as for remediation")

	toolCtx.AccountId = "other-acct"
	_, err = workspaceRelayTarget(toolCtx, tools.RelayJobKubectl, "", "kubectl get pods")
	require.ErrorContains(t, err, "access denied", "the grant is scoped to ws-acct")
}

func TestExecutionTokenClaimsAreValidated(t *testing.T) {
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("ws-acct", "t1")
	stubTenantAccounts(t, "ws-acct")
	sign := func(claims workspace.WorkspaceTokenClaims) string {
		s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(config.Config.LlmServerJwtSecret))
		require.NoError(t, err)
		return s
	}
	live := jwt.RegisteredClaims{Audience: jwt.ClaimStrings{workspace.AudienceWorkspaceExecute}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))}
	user := &security.WorkspaceGrants{UserId: "u1", Roles: []string{security.AUTH_TENANT_ADMIN_ROLE}, AccountIds: []string{"ws-acct"}}

	for name, claims := range map[string]workspace.WorkspaceTokenClaims{
		"super admin grants":                  {AccountId: "ws-acct", TenantId: "t1", Grants: &security.WorkspaceGrants{UserId: "u1", Roles: []string{security.AUTH_SUPER_ADMIN_FULL_ROLE}}, RegisteredClaims: live},
		"grants without the execute audience": {AccountId: "ws-acct", TenantId: "t1", Grants: user, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: live.ExpiresAt}},
		"execute audience without grants":     {AccountId: "ws-acct", TenantId: "t1", RegisteredClaims: live},
		"execute token without tenant":        {AccountId: "ws-acct", Grants: user, RegisteredClaims: live},
		"target outside the grants":           {AccountId: "ws-acct", TenantId: "t1", TargetAccountId: "not-granted", Grants: user, RegisteredClaims: live},
		"expired": {AccountId: "ws-acct", TenantId: "t1", Grants: user, RegisteredClaims: jwt.RegisteredClaims{
			Audience: live.Audience, ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Second)),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := authorizeWorkspaceRequest(workspaceTokenRequest(sign(claims)), "ws-acct", nil, nil)
			require.Error(t, err)
		})
	}
}

func TestVirtualKubectlConfigUsesAuthorizedContexts(t *testing.T) {
	const workspaceAccount = "virtual-config-workspace"
	tools.StubTenantClusters(t, "virtual-config-tenant", []core.ToolConfig{
		{Name: "k8s-prod", Values: []core.ToolConfigValue{{Name: "id", Value: workspaceAccount}}},
		{Name: "k8s-dev", Values: []core.ToolConfigValue{{Name: "id", Value: "virtual-config-dev"}}},
		{Name: "k8s: dev #1", Values: []core.ToolConfigValue{{Name: "id", Value: "virtual-config-special"}}},
		{Name: "k8s-secret", Values: []core.ToolConfigValue{{Name: "id", Value: "virtual-config-secret"}}},
	})
	ctx := security.NewRequestContextForTenantAccountAdmin("virtual-config-tenant", "user", []string{workspaceAccount, "virtual-config-dev", "virtual-config-special"})

	request := WorkspaceExecuteRequest{
		AccountId:  workspaceAccount,
		ConfigName: "k8s-prod",
		Command:    "kubectl config get-contexts -o name",
	}
	result, handled, err := virtualKubectlConfig(ctx, request, "k8s-prod")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, "k8s-dev\nk8s-prod\nk8s-dev-1\n", result)
	require.NotContains(t, result, "k8s-secret")

	tools.StubClusterConnections(t, map[string]tools.ClusterConnection{
		workspaceAccount:     {Connected: true},
		"virtual-config-dev": {Connected: false},
	})
	request.Command = "kubectl config get-contexts"
	result, handled, err = virtualKubectlConfig(ctx, request, "k8s-prod")
	require.NoError(t, err)
	require.True(t, handled)
	require.Contains(t, result, "CURRENT   NAME   CLUSTER   AUTHINFO   STATUS   LAST-SEEN\n")
	require.Contains(t, result, "*         k8s-prod   k8s-prod   nubi-user   Connected   never\n")
	require.Contains(t, result, "k8s-dev   k8s-dev   nubi-user   Disconnected   never\n")
	require.Contains(t, result, "k8s-dev-1   k8s-dev-1   nubi-user   Unknown   -\n", "a cluster with no agent row has no status")

	request.Command = "kubectl config current-context"
	result, handled, err = virtualKubectlConfig(ctx, request, "k8s-prod")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, "k8s-prod\n", result)

	request.Command = "kubectl config get-clusters"
	result, handled, err = virtualKubectlConfig(ctx, request, "k8s-prod")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, "NAME\nk8s-dev\nk8s-prod\nk8s-dev-1\n", result)
	require.NotContains(t, result, "k8s-secret")

	request.Command = "kubectl config use-context k8s-dev"
	_, handled, err = virtualKubectlConfig(ctx, request, "k8s-prod")
	require.True(t, handled)
	require.ErrorContains(t, err, "read-only")

	request.Command = "kubectl config view"
	result, handled, err = virtualKubectlConfig(ctx, request, "k8s-prod")
	require.NoError(t, err)
	require.True(t, handled)
	parsed, err := common.DecodeYamlToMap(result)
	require.NoError(t, err, "context names must be safely serialized as YAML")
	require.Equal(t, "k8s-prod", parsed["current-context"])
	contexts := parsed["contexts"].([]any)
	require.Equal(t, "k8s-dev-1", contexts[2].(map[string]any)["name"])
}

func TestKubectlContextAliasesAreShellSafeAndResolvable(t *testing.T) {
	const workspaceAccount = "context-alias-workspace"
	tools.StubTenantClusters(t, "context-alias-tenant", []core.ToolConfig{
		{Name: "solar winds POC", Values: []core.ToolConfigValue{{Name: "id", Value: "solar-account"}}},
		{Name: "plain", Values: []core.ToolConfigValue{{Name: "id", Value: workspaceAccount}}},
	})
	ctx := security.NewRequestContextForTenantAccountAdmin("context-alias-tenant", "user", []string{workspaceAccount, "solar-account"})

	result, handled, err := virtualKubectlConfig(ctx, WorkspaceExecuteRequest{
		AccountId: workspaceAccount,
		Command:   "kubectl config get-contexts -o name",
	}, "plain")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, "plain\nsolar-winds-POC\n", result)

	req := WorkspaceExecuteRequest{Command: "kubectl --context solar-winds-POC get pods"}
	require.NoError(t, normalizeKubectlProxyRequest(&req))
	require.Equal(t, "solar-winds-POC", req.TargetName)
	require.Equal(t, "solar winds POC", mustResolveKubectlContextName(t, ctx, workspaceAccount, req.TargetName))

	// Existing callers that quote the original integration name remain valid.
	require.Equal(t, "solar winds POC", mustResolveKubectlContextName(t, ctx, workspaceAccount, "solar winds POC"))
}

func TestKubectlContextAliasesDisambiguateSanitizedCollisions(t *testing.T) {
	contexts := []core.ToolConfig{
		{Name: "solar winds", Values: []core.ToolConfigValue{{Name: "id", Value: "account-a"}}},
		{Name: "solar-winds", Values: []core.ToolConfigValue{{Name: "id", Value: "account-b"}}},
	}
	aliases := tools.KubernetesTargetAliases(contexts)
	require.Len(t, aliases, 2)
	require.NotEqual(t, strings.ToLower(aliases[0].Name), strings.ToLower(aliases[1].Name))
	require.Regexp(t, `^solar-winds-[0-9a-f]{8}$`, aliases[0].Name)
	require.Regexp(t, `^solar-winds-[0-9a-f]{8}$`, aliases[1].Name)

	// Force a second-order collision with the first stable hashed alias. Its
	// fallback must retain that hash rather than reverting to an order-sensitive
	// suffix on the unhashed base.
	hashedAlias := aliases[0].Name
	aliases = tools.KubernetesTargetAliases([]core.ToolConfig{
		{Name: hashedAlias, Values: []core.ToolConfigValue{{Name: "id", Value: "account-c"}}},
		contexts[0],
		contexts[1],
	})
	require.Equal(t, hashedAlias, aliases[0].Name)
	require.Equal(t, hashedAlias+"-2", aliases[1].Name)
}

func mustResolveKubectlContextName(t *testing.T, ctx *security.RequestContext, accountID, requested string) string {
	t.Helper()
	target, err := resolveKubectlContext(ctx, accountID, requested)
	require.NoError(t, err)
	return target.Name
}

func TestKubectlConfigIndexOnlyMatchesSubcommand(t *testing.T) {
	require.Equal(t, 0, kubectlConfigIndex([]string{"config", "get-contexts"}))
	require.Equal(t, 2, kubectlConfigIndex([]string{"--request-timeout", "5s", "config", "view"}))
	require.Equal(t, 2, kubectlConfigIndex([]string{"-v", "5", "config", "view"}))
	require.Equal(t, 1, kubectlConfigIndex([]string{"--v=5", "config", "view"}))
	require.Equal(t, 2, kubectlConfigIndex([]string{"--vmodule", "loader=2", "config", "view"}))
	require.Equal(t, -1, kubectlConfigIndex([]string{"get", "config", "-n", "default"}))
}

func TestNormalizeKubectlProxyRequestExtractsConcreteContext(t *testing.T) {
	tests := []struct {
		name       string
		command    string
		wantCmd    string
		wantTarget string
		wantErr    string
	}{
		{name: "separate", command: "kubectl get pods --context prod -A", wantCmd: "kubectl 'get' 'pods' '-A'", wantTarget: "prod"},
		{name: "equals and quoting", command: "kubectl --context=dev logs 'api pod'", wantCmd: "kubectl 'logs' 'api pod'", wantTarget: "dev"},
		{name: "default", command: "kubectl get nodes", wantCmd: "kubectl 'get' 'nodes'"},
		{name: "jsonpath braces", command: "kubectl get namespace kube-system -o 'jsonpath={.metadata.uid}'", wantCmd: "kubectl 'get' 'namespace' 'kube-system' '-o' 'jsonpath={.metadata.uid}'"},
		{name: "single quote", command: `kubectl get pods -l 'owner=o'\''reilly'`, wantCmd: "kubectl 'get' 'pods' '-l' 'owner=o'\\''reilly'"},
		{name: "missing", command: "kubectl get pods --context", wantErr: "requires a value"},
		{name: "conflict", command: "kubectl --context=a get pods --context b", wantErr: "more than one context"},
		{name: "wrong executable", command: "helm get pods", wantErr: "must start with kubectl"},
		{name: "invalid quoting", command: "kubectl get 'pods", wantErr: "unable to parse"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := WorkspaceExecuteRequest{Command: tc.command}
			err := normalizeKubectlProxyRequest(&req)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantCmd, req.Command)
			require.Equal(t, tc.wantTarget, req.TargetName)
		})
	}

}

func TestNormalizeHelmProxyRequestExtractsConcreteContext(t *testing.T) {
	for _, tc := range []struct {
		command    string
		wantCmd    string
		wantTarget string
		wantErr    string
	}{
		{command: "helm list -A", wantCmd: "helm 'list' '-A'"},
		{command: "helm --kube-context dev list -A", wantCmd: "helm 'list' '-A'", wantTarget: "dev"},
		{command: "helm list --kube-context=prod", wantCmd: "helm 'list'", wantTarget: "prod"},
		{command: "helm list --kube-context", wantErr: "requires a value"},
		{command: "helm --kube-context -n default list", wantErr: "requires a value"},
		{command: "helm list --kube-context=-n", wantErr: "requires a value"},
		{command: "helm list --kube-context --kube-apiserver=https://other", wantErr: "requires a value"},
		{command: "helm --kube-context=dev list --kube-context prod", wantErr: "more than one cluster"},
		{command: "helm list --kube-apiserver=https://other", wantErr: "not allowed"},
		{command: "helm list --kubeconfig /tmp/config", wantErr: "not allowed"},
		{command: "kubectl get pods", wantErr: "must start with helm"},
	} {
		req := WorkspaceExecuteRequest{Command: tc.command}
		err := normalizeHelmProxyRequest(&req)
		if tc.wantErr != "" {
			require.ErrorContains(t, err, tc.wantErr)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tc.wantCmd, req.Command)
		require.Equal(t, tc.wantTarget, req.TargetName)
	}
}

// The shim prints `result` and exits 1 only when `error` is set; a non-200 makes
// it print the raw body instead of the command output. A non-zero exit from the
// relay must therefore stay 200 with both fields.
func TestWorkspaceExecuteReply(t *testing.T) {
	notFound := "Error from server (NotFound): pods \"gone\" not found\n"

	status, body := workspaceExecuteReply(notFound, &tools.RelayCommandExitError{ExitCode: 1})
	assert.Equal(t, http.StatusOK, status, "non-zero exit must stay 200 so the shim prints the output")
	assert.Equal(t, notFound, body["result"])
	assert.Equal(t, "failed", body["status"])
	assert.Equal(t, 1, body["exit_code"])
	assert.Equal(t, "command exited with status 1", body["error"])

	status, body = workspaceExecuteReply("pod/app-1 Running\n", nil)
	assert.Equal(t, http.StatusOK, status)
	assert.NotContains(t, body, "error")

	status, body = workspaceExecuteReply(nil, errors.New("unable to access relay server"))
	assert.Equal(t, http.StatusInternalServerError, status)
	assert.Equal(t, "unable to access relay server", body["error"])

	// A request the cluster agent refused fails the command like a non-zero
	// exit, with the agent's reason as the printed output.
	refusal := `kubectl: verb "patch" not in read-only allowlist`
	status, body = workspaceExecuteReply(refusal, &tools.RelayCommandRefusedError{StatusCode: 500, Message: refusal})
	assert.Equal(t, http.StatusOK, status, "a refusal must stay 200 so the shim prints the agent's reason")
	assert.Equal(t, refusal, body["result"])
	assert.Equal(t, "failed", body["status"])
	assert.Equal(t, 1, body["exit_code"])
	assert.Contains(t, body["error"], refusal)

	// Output over the size limit fails the command with the advice on how to
	// narrow it, not the shim's "Server returned 500" wrapper (#42521).
	tooLarge := &tools.RelayOutputTooLargeError{Bytes: 484 << 20, Limit: 32 << 20}
	status, body = workspaceExecuteReply(nil, tooLarge)
	assert.Equal(t, http.StatusOK, status, "output over the limit must stay 200 so the shim prints the advice")
	assert.NotContains(t, body, "result", "the shim prints a result to stdout, into the command's pipe")
	assert.Contains(t, body["error"], "484.0 MB (limit 32.0 MB)")

	// A kubectl command llm-server's own policy blocks fails the command with
	// the policy reason, not the shim's "Server returned 500" wrapper (#42518).
	blocked := &tools.CommandBlockedError{Message: `kubectl: access to "secrets" is blocked`}
	status, body = workspaceExecuteReply(nil, blocked)
	assert.Equal(t, http.StatusOK, status, "a policy block must stay 200 so the shim prints the reason")
	assert.Equal(t, "failed", body["status"])
	assert.Equal(t, 1, body["exit_code"])
	assert.Equal(t, blocked.Message, body["error"])
	assert.NotContains(t, body, "result", "the shim prints a result to stdout, into the command's pipe")

	// A cloud command cloud-collector refused, such as credentials it could
	// not assume, fails the same way (#42518).
	assumeRole := &cloud.ExecutorRefusedError{StatusCode: 500, Message: "AssumeRole: AccessDenied"}
	status, body = workspaceExecuteReply(nil, fmt.Errorf("execute: %w", assumeRole))
	assert.Equal(t, http.StatusOK, status, "a cloud-collector refusal must stay 200 so the shim prints the reason")
	assert.Equal(t, "failed", body["status"])
	assert.Contains(t, body["error"], "cloud CLI executor: AssumeRole: AccessDenied")
	assert.NotContains(t, body, "result")

	// A gateway error means cloud-collector was unreachable, not that the
	// command failed, so it stays a server error.
	status, _ = workspaceExecuteReply(nil, &cloud.ExecutorRefusedError{StatusCode: 503, Message: "Service Unavailable"})
	assert.Equal(t, http.StatusInternalServerError, status)

	// A cluster whose agent is not connected fails the command with an
	// actionable reason instead of the shim's "Server returned 500" wrapper.
	status, body = workspaceExecuteReply(nil, errors.New("agent not connected"))
	assert.Equal(t, http.StatusOK, status, "agent not connected must stay 200 so the shim prints the reason")
	assert.Equal(t, "failed", body["status"])
	assert.Equal(t, 1, body["exit_code"])
	assert.Equal(t, "agent not connected", body["error"])
	assert.Contains(t, body["result"], "agent not connected")
	assert.Contains(t, body["result"], "Do not switch to another cluster, account, or integration")
}

// The workspace's per-account config list only holds its own cluster, so a
// per-call target on another cluster must be found by name across the tenant.
func TestWorkspaceRelayTargetResolvesOtherTenantCluster(t *testing.T) {
	const workspaceAccount = "relay-target-workspace"
	clusters := []core.ToolConfig{
		{Name: "k8s-prod", Values: []core.ToolConfigValue{{Name: "id", Value: workspaceAccount}}},
		{Name: "k8s-dev", Values: []core.ToolConfigValue{{Name: "id", Value: "relay-target-dev"}}},
	}
	tools.StubTenantClusters(t, "relay-tenant", clusters)

	ctx := core.NbToolContext{
		Ctx:       security.NewRequestContextForTenantAccountAdmin("relay-tenant", "user", []string{workspaceAccount, "relay-target-dev"}),
		AccountId: workspaceAccount,
		// What NewNbToolContext yields when the requested name is not in the
		// workspace account's narrowed list.
		ToolConfig: core.ToolConfig{},
	}
	target, err := workspaceRelayTarget(ctx, tools.RelayJobKubectl, "k8s-dev", "kubectl get pods")
	require.NoError(t, err)
	require.Equal(t, "relay-target-dev", target)

	_, err = workspaceRelayTarget(ctx, tools.RelayJobKubectl, "k8s-unknown", "kubectl get pods")
	require.ErrorContains(t, err, "unavailable")

	ctx.Ctx = security.NewRequestContextForTenantAccountAdmin("relay-tenant", "user", []string{workspaceAccount})
	_, err = workspaceRelayTarget(ctx, tools.RelayJobKubectl, "k8s-dev", "kubectl get pods")
	require.ErrorContains(t, err, "unavailable", "a cluster the caller cannot read is not resolvable")
}

func TestWorkspaceProxyResolvesTwoConcreteContextsIndependently(t *testing.T) {
	const workspaceAccount = "relay-multi-context-workspace"
	tools.StubTenantClusters(t, "relay-multi-context-tenant", []core.ToolConfig{
		{Name: "k8s-dev", Values: []core.ToolConfigValue{{Name: "id", Value: "relay-multi-dev"}}},
		{Name: "k8s-prod", Values: []core.ToolConfigValue{{Name: "id", Value: "relay-multi-prod"}}},
		{Name: "solar winds POC", Values: []core.ToolConfigValue{{Name: "id", Value: "relay-multi-solar"}}},
	})
	toolCtx := core.NbToolContext{
		Ctx:       security.NewRequestContextForTenantAccountAdmin("relay-multi-context-tenant", "user", []string{workspaceAccount, "relay-multi-dev", "relay-multi-prod", "relay-multi-solar"}),
		AccountId: workspaceAccount,
	}

	for _, tc := range []struct {
		context string
		account string
	}{
		{context: "k8s-dev", account: "relay-multi-dev"},
		{context: "k8s-prod", account: "relay-multi-prod"},
		{context: "solar-winds-POC", account: "relay-multi-solar"},
	} {
		req := WorkspaceExecuteRequest{Command: "kubectl --context " + common.ShellEscape(tc.context) + " get pods"}
		require.NoError(t, normalizeKubectlProxyRequest(&req))
		require.Equal(t, "kubectl 'get' 'pods'", req.Command)
		target, err := workspaceRelayTarget(toolCtx, tools.RelayJobKubectl, req.TargetName, req.Command)
		require.NoError(t, err)
		require.Equal(t, tc.account, target)
	}
}

func TestWorkspaceExecuteAuditUsesResolvedTargetAndOutcome(t *testing.T) {
	ctx := security.NewRequestContextForTenantAccountAdmin("audit-tenant", "audit-user", []string{"workspace", "target"})
	req := WorkspaceExecuteRequest{AccountId: "workspace", Tool: "kubectl", Command: "kubectl get pods", TargetName: "k8s-dev"}

	success := workspaceExecuteAudit(ctx, req, "kubectl", "target", true).Audits[0]
	require.Equal(t, "target", success.AccountId)
	require.Equal(t, "audit-tenant", success.TenantId)
	require.Equal(t, "audit-user", success.UserId)
	require.Equal(t, audit.EventStatusSuccess, success.EventStatus)
	require.Equal(t, "workspace", success.EventAttr["workspace_account_id"])
	require.Equal(t, "k8s-dev", success.EventAttr["target_context"])
	require.Equal(t, "kubectl get pods", success.EventAttr["command"])

	failure := workspaceExecuteAudit(ctx, req, "kubectl", "target", false).Audits[0]
	require.Equal(t, audit.EventStatusFailure, failure.EventStatus)
}

// auditedCommandShapes are the shapes in which commands relayed from the
// workspace carried a credential into the audit log; keep is a part of the
// command that must survive the masking.
var auditedCommandShapes = []struct {
	name, command, keep string
}{
	{"connection string", "psql postgresql://postgres:Qv7rTx2mWp9z@192.0.2.10:5432/app -c 'SELECT id FROM accounts'", "@192.0.2.10:5432/app -c 'SELECT id FROM accounts'"},
	{"url basic auth", "kubectl 'exec' '-n' 'monitoring' 'deployment/grafana' '--' 'curl' '-s' 'http://admin:Qv7rTx2mWp9z@localhost:3000/api/v1/provisioning/alert-rules'", "@localhost:3000/api/v1/provisioning/alert-rules"},
	{"password env", "kubectl 'exec' 'db-0' '-n' 'shop' '--' 'env' 'PGPASSWORD=Qv7rTx2mWp9z' 'psql' '-U' 'app_user' '-d' 'app_db' '-c' 'SHOW work_mem;'", "'psql' '-U' 'app_user'"},
	{"token argument", `kubectl 'exec' 'notifier-0' '--' 'python3' '-c' 'from slack_sdk.web.client import WebClient; c = WebClient(token="Qv7rTx2mWp9z"); print(c.retry_handlers)'`, "print(c.retry_handlers)"},
	// Shapes tool-output masking alone missed: a credential carried by a flag.
	{"token flag", "kubectl 'get' 'pods' '-n' 'shop' '--token' 'Qv7rTx2mWp9z'", "'get' 'pods' '-n' 'shop'"},
	{"mysql -p", "kubectl 'exec' 'db-0' '--' 'mysql' '-uroot' '-pQv7rTx2mWp9z' '-e' 'SHOW TABLES'", "'-e' 'SHOW TABLES'"},
	{"redis-cli -a", "kubectl 'exec' 'cache-0' '--' 'redis-cli' '-a' 'Qv7rTx2mWp9z' 'INFO'", "'INFO'"},
	{"curl -u", "kubectl 'exec' 'grafana-0' '--' 'curl' '-s' '-u' 'admin:Qv7rTx2mWp9z' 'http://localhost:3000/api/health'", "'http://localhost:3000/api/health'"},
	{"jwt bearer token", "kubectl get pods --token=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJRdjdyVHgybVdwOXoifQ.Qv7rTx2mWp9zQv7rTx2mWp9z", "kubectl get pods"},
}

// The audit keeps the command but not the credential in it.
func TestWorkspaceExecuteAuditMasksCredentials(t *testing.T) {
	const secret = "Qv7rTx2mWp9z"
	ctx := security.NewRequestContextForTenantAccountAdmin("audit-tenant", "audit-user", []string{"workspace"})
	for _, tc := range auditedCommandShapes {
		t.Run(tc.name, func(t *testing.T) {
			req := WorkspaceExecuteRequest{AccountId: "workspace", Tool: "kubectl", Command: tc.command}
			a := workspaceExecuteAudit(ctx, req, "kubectl", "workspace", true).Audits[0]
			stored, err := json.Marshal(a)
			require.NoError(t, err)
			require.NotContains(t, string(stored), secret)
			command := a.EventAttr["command"].(string)
			require.Contains(t, command, "[REDACTED:")
			require.Contains(t, command, tc.keep)
			require.Equal(t, map[string]any{"command": command}, a.EventState)
			require.Equal(t, tc.command, req.Command, "the relayed command is not changed")
		})
	}

	t.Run("arguments", func(t *testing.T) {
		req := WorkspaceExecuteRequest{AccountId: "workspace", Tool: "psql", Command: "psql", Arguments: map[string]any{
			"password": secret,
			"dsn":      "postgresql://app:" + secret + "@db.example.com/app",
			"query":    "SELECT 1",
		}}
		a := workspaceExecuteAudit(ctx, req, "psql", "workspace", true).Audits[0]
		stored, err := json.Marshal(a)
		require.NoError(t, err)
		require.NotContains(t, string(stored), secret)
		args := a.EventAttr["arguments"].(map[string]any)
		require.Equal(t, "SELECT 1", args["query"])
		require.Contains(t, args["dsn"], "@db.example.com/app")
		require.Equal(t, secret, req.Arguments["password"], "the relayed arguments are not changed")
	})

	t.Run("command-line arguments", func(t *testing.T) {
		req := WorkspaceExecuteRequest{AccountId: "workspace", Tool: "redis", Command: "redis-cli INFO", Arguments: map[string]any{
			"extra_args": "--tls --password " + secret,
			"nested":     map[string]any{"cmd": "redis-cli -a " + secret + " INFO"},
		}}
		a := workspaceExecuteAudit(ctx, req, "redis", "workspace", true).Audits[0]
		stored, err := json.Marshal(a)
		require.NoError(t, err)
		require.NotContains(t, string(stored), secret)
		args := a.EventAttr["arguments"].(map[string]any)
		require.Contains(t, args["extra_args"], "--tls --password")
		require.Contains(t, args["nested"].(map[string]any)["cmd"], " INFO")
		require.Equal(t, "--tls --password "+secret, req.Arguments["extra_args"], "the relayed arguments are not changed")
	})
}

// A database, cache or broker command bound to another account uses that
// account's integration of the same name and is relayed there; anything else
// keeps the workspace's own account.
func TestWorkspaceBoundIntegration(t *testing.T) {
	restore := integrationConfigByName
	t.Cleanup(func() { integrationConfigByName = restore })
	integrationConfigByName = func(_ *security.RequestContext, account string, _ core.NBTool, name string) (core.ToolConfig, error) {
		if account == "prod-id" && name == "prod-pg" {
			return core.ToolConfig{Id: "pg-2", Name: "prod-pg"}, nil
		}
		return core.ToolConfig{}, errors.New("2 integrations named orders-db are connected to the selected account; none was used")
	}
	workspaceCtx := core.NbToolContext{AccountId: "ws-id", TargetAccountId: "ws-id", ToolConfig: core.ToolConfig{Id: "pg-1", Name: "prod-pg"}}

	got, err := workspaceBoundIntegration(workspaceCtx, tools.PostgresExecuteTool{}, tools.RelayJobPostgres, "prod-id", "prod-pg")
	require.NoError(t, err)
	assert.Equal(t, "prod-id", got.AccountId, "relayed to the target account")
	assert.Equal(t, "pg-2", got.ToolConfig.Id, "the target's prod-pg, not the workspace account's integration of the same name")
	target, err := workspaceRelayTarget(got, tools.RelayJobPostgres, "prod-pg", "select 1")
	require.NoError(t, err)
	assert.Equal(t, "prod-id", target)

	_, err = workspaceBoundIntegration(workspaceCtx, tools.PostgresExecuteTool{}, tools.RelayJobPostgres, "prod-id", "orders-db")
	assert.ErrorContains(t, err, "none was used")

	for name, tc := range map[string]struct {
		job    tools.RelayJob
		target string
	}{
		"own account":        {tools.RelayJobPostgres, "ws-id"},
		"not bound":          {tools.RelayJobPostgres, ""},
		"not an integration": {tools.RelayJobKubectl, "prod-id"},
	} {
		got, err := workspaceBoundIntegration(workspaceCtx, tools.PostgresExecuteTool{}, tc.job, tc.target, "prod-pg")
		require.NoError(t, err, name)
		assert.Equal(t, workspaceCtx, got, name)
	}
}

// The SQL and ArgoCD jobs relay to another account's integration like Postgres.
func TestWorkspaceBoundIntegration_PerCallJobs(t *testing.T) {
	restore := integrationConfigByName
	t.Cleanup(func() { integrationConfigByName = restore })
	integrationConfigByName = func(_ *security.RequestContext, account string, _ core.NBTool, name string) (core.ToolConfig, error) {
		return core.ToolConfig{Id: account + "/" + name, Name: name}, nil
	}
	workspaceCtx := core.NbToolContext{AccountId: "ws-id", TargetAccountId: "ws-id", ToolConfig: core.ToolConfig{Id: "own", Name: "db-2"}}
	for job, tool := range map[tools.RelayJob]core.NBTool{
		tools.RelayJobMysql:      tools.MySQLExecuteTool{},
		tools.RelayJobMssql:      tools.MSSQLExecuteTool{},
		tools.RelayJobOracle:     tools.OracleExecuteTool{},
		tools.RelayJobClickhouse: tools.ClickhouseExecuteTool{},
		tools.RelayJobArgoCD:     tools.ArgoCDExecuteTool{},
	} {
		got, err := workspaceBoundIntegration(workspaceCtx, tool, job, "prod-id", "db-2")
		require.NoError(t, err, job)
		assert.Equal(t, "prod-id", got.AccountId, job)
		assert.Equal(t, "prod-id/db-2", got.ToolConfig.Id, "%s: the target's integration of that name", job)
	}
}

// A bee's command carries its run's grant scope: the proxy reads the target
// through the bee's k8s grant, as the run itself did.
func TestWorkspaceTokenCarriesAGrantScopedRun(t *testing.T) {
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("bee-workspace", "bee-tenant")
	stubTenantAccounts(t, "bee-workspace", "bee-target")
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"bee-tenant","UserId":"bee","AccountIds":["bee-workspace","bee-target"],"ScopedCustomPermissions":{"bee-target":{"k8s:Read":true}}}`), &sc))
	person := security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)

	// A person whose access to the target comes from a k8s:Read grant reads it
	// too; with no grant there the target stays out of reach.
	_, err := workspace.ExecutionToken(person, "bee-workspace", "bee-target", "", time.Minute)
	require.NoError(t, err, "a person's k8s:Read grant reaches the target")
	var noGrant security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"bee-tenant","UserId":"bee","AccountIds":["bee-workspace","bee-target"]}`), &noGrant))
	_, err = workspace.ExecutionToken(security.NewRequestContext(context.Background(), &noGrant, slog.Default(), nil, nil), "bee-workspace", "bee-target", "", time.Minute)
	require.ErrorContains(t, err, "access denied", "no built-in role and no grant on the target")

	token, err := workspace.ExecutionToken(security.WithGrantScopedRun(person), "bee-workspace", "bee-target", "", time.Minute)
	require.NoError(t, err)
	ctx, err := authorizeWorkspaceRequest(workspaceTokenRequest(token), "bee-workspace", nil, nil)
	require.NoError(t, err)
	assert.True(t, security.IsGrantScopedRun(ctx))
}

// readOnlyProxySetup stubs what admitWorkspaceInvocation reaches beyond the
// token: the target recording, the tenant flag and the proxy mode.
func readOnlyProxySetup(t *testing.T, mode string, tenantReadOnly bool) *[]string {
	t.Helper()
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("ro-workspace", "ro-tenant")
	stubTenantAccounts(t, "ro-workspace", "ro-target")
	restoreRecord, restoreTenant, restoreMode := recordConversationTarget, workspaceTenantReadOnly, config.Config.LlmServerWorkspaceReadOnlyToken
	t.Cleanup(func() {
		recordConversationTarget, workspaceTenantReadOnly, config.Config.LlmServerWorkspaceReadOnlyToken = restoreRecord, restoreTenant, restoreMode
	})
	recorded := &[]string{}
	recordConversationTarget = func(_, _, targetID, _ string) error {
		*recorded = append(*recorded, targetID)
		return nil
	}
	workspaceTenantReadOnly = func(*security.RequestContext, string) bool { return tenantReadOnly }
	config.Config.LlmServerWorkspaceReadOnlyToken = mode
	return recorded
}

// authorizedWorkspaceRequest mints an execution token from ctx and
// authorizes it as the proxy does.
func authorizedWorkspaceRequest(t *testing.T, ctx *security.RequestContext, target string) (*gin.Context, *security.RequestContext) {
	t.Helper()
	token, err := workspace.ExecutionToken(ctx, "ro-workspace", target, "ro-conv", time.Minute)
	require.NoError(t, err)
	c := workspaceTokenRequest(token)
	authorized, err := authorizeWorkspaceRequest(c, "ro-workspace", nil, nil)
	require.NoError(t, err)
	return c, authorized
}

func proxyKubectl(t *testing.T, command string) string {
	t.Helper()
	req := WorkspaceExecuteRequest{Command: command}
	require.NoError(t, normalizeKubectlProxyRequest(&req))
	return req.Command
}

// A read-only run's token makes the proxy send only reads, even for a caller
// whose grants admit the write (#42987).
func TestReadOnlyRunTokenSendsOnlyReads(t *testing.T) {
	recorded := readOnlyProxySetup(t, workspaceReadOnlyEnforce, false)
	admin := security.NewRequestContextForTenantAccountAdmin("ro-tenant", "user", []string{"ro-workspace", "ro-target"})
	c, ctx := authorizedWorkspaceRequest(t, security.WithReadOnlyRun(admin), "")
	require.True(t, security.IsReadOnlyRun(ctx), "the read_only claim reaches the proxy's context")

	deletePod := proxyKubectl(t, "kubectl delete pod api-1")
	target, err := workspaceRelayTarget(core.NbToolContext{Ctx: ctx, AccountId: "ro-workspace"}, tools.RelayJobKubectl, "", deletePod)
	require.NoError(t, err, "the caller's grants admit the write")
	require.Equal(t, "ro-workspace", target)

	for _, tc := range []struct{ tool, command string }{
		{"kubectl", deletePod},
		{"kubectl", proxyKubectl(t, "kubectl apply -f deploy.yaml")},
		{"kubectl", proxyKubectl(t, "kubectl -n shop scale deployment api --replicas=0")},
		{"kubectl", proxyKubectl(t, "kubectl port-forward svc/db 5432:5432")},
		{"kubectl", proxyKubectl(t, "kubectl proxy")},
		{"kubectl", proxyKubectl(t, "kubectl cp shop/db-0:/etc/passwd passwd")},
		{"kubectl", proxyKubectl(t, "kubectl exec db-0 -- sh -c 'rm -rf /data'")},
		{"kubectl", proxyKubectl(t, "kubectl frobnicate pods")},
		{"helm", "helm 'upgrade' 'api' './chart'"},
		{"helm", "helm 'uninstall' 'api'"},
		{"ssh", "ssh host rm -rf /var/log"},
		{"argocd", "argocd app sync api"},
	} {
		status, refusal := admitWorkspaceInvocation(c, ctx, "ro-workspace", tc.tool, tc.command, "ro-workspace")
		assert.Equal(t, http.StatusForbidden, status, tc.command)
		assert.Contains(t, refusal, "read-only", tc.command)
	}
	require.Empty(t, *recorded, "a refused command is not recorded or sent")

	for _, tc := range []struct{ tool, command string }{
		{"kubectl", proxyKubectl(t, "kubectl get pods -A")},
		{"kubectl", proxyKubectl(t, "kubectl -n shop logs api-1 --tail 100")},
		{"kubectl", proxyKubectl(t, "kubectl describe pod api-1")},
		{"helm", "helm 'list' '-A'"},
		{"psql", "psql -c 'select 1'"},
	} {
		status, refusal := admitWorkspaceInvocation(c, ctx, "ro-workspace", tc.tool, tc.command, "ro-workspace")
		assert.Equal(t, 0, status, tc.command)
		assert.Empty(t, refusal, tc.command)
	}
	require.Len(t, *recorded, 5, "each read is recorded before it is sent")
}

// shadow and off send the write; a person's run sends it unless the tenant has
// AI set to read-only.
func TestReadOnlyProxyModesAndTenantFlag(t *testing.T) {
	admin := security.NewRequestContextForTenantAccountAdmin("ro-tenant", "user", []string{"ro-workspace", "ro-target"})
	deletePod := "kubectl 'delete' 'pod' 'api-1'"

	for _, mode := range []string{workspaceReadOnlyShadow, workspaceReadOnlyOff} {
		readOnlyProxySetup(t, mode, false)
		c, ctx := authorizedWorkspaceRequest(t, security.WithReadOnlyRun(admin), "")
		_, refusal := admitWorkspaceInvocation(c, ctx, "ro-workspace", "kubectl", deletePod, "ro-workspace")
		assert.Empty(t, refusal, mode)
	}

	readOnlyProxySetup(t, workspaceReadOnlyEnforce, false)
	c, ctx := authorizedWorkspaceRequest(t, admin, "")
	require.False(t, security.IsReadOnlyRun(ctx), "a person's token carries no read_only claim")
	_, refusal := admitWorkspaceInvocation(c, ctx, "ro-workspace", "kubectl", deletePod, "ro-workspace")
	assert.Empty(t, refusal, "a person's write is left to the planner's approval")

	readOnlyProxySetup(t, workspaceReadOnlyEnforce, true)
	c, ctx = authorizedWorkspaceRequest(t, admin, "")
	status, refusal := admitWorkspaceInvocation(c, ctx, "ro-workspace", "kubectl", deletePod, "ro-workspace")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Contains(t, refusal, "read-only", "a read-only tenant's write is refused at the proxy")
}

// A token bound to one target reaches no other, and a command whose target
// can't be recorded is not sent.
func TestAdmitWorkspaceInvocationKeepsTheBindingAndRecording(t *testing.T) {
	readOnlyProxySetup(t, workspaceReadOnlyEnforce, false)
	admin := security.NewRequestContextForTenantAccountAdmin("ro-tenant", "user", []string{"ro-workspace", "ro-target"})
	c, ctx := authorizedWorkspaceRequest(t, admin, "ro-target")

	status, refusal := admitWorkspaceInvocation(c, ctx, "ro-workspace", "kubectl", "kubectl 'delete' 'pod' 'api-1'", "ro-workspace")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "workspace token does not permit the selected target", refusal, "an approved write's token stays on its target")

	recordConversationTarget = func(_, _, _, _ string) error { return errors.New("db down") }
	status, refusal = admitWorkspaceInvocation(c, ctx, "ro-workspace", "kubectl", "kubectl 'get' 'pods'", "ro-target")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, errWorkspaceTargetNotRecorded, refusal)
}
