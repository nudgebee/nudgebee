package audit

import (
	"context"
	"errors"
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/security"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
)

const txTestUserId = "3f1c2a9e-5b7d-4e8a-9c0f-1a2b3c4d5e6f"

func txTestTx(t *testing.T) (TxExecer, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectBegin()
	tx, err := db.Begin()
	require.NoError(t, err)
	return tx, mock
}

// txTestContext builds a request context from the security context's wire
// form, the only way to set roles from outside the security package.
func txTestContext(t *testing.T, ctx context.Context, wire string) *security.RequestContext {
	t.Helper()
	sc := &security.SecurityContext{}
	require.NoError(t, common.UnmarshalJson([]byte(wire), sc))
	return security.NewRequestContext(ctx, sc, slog.Default(), nil, nil)
}

func TestSetTxAuditContext(t *testing.T) {
	traceId := trace.TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36}
	traced := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceId,
		SpanID:  trace.SpanID{0, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7},
	}))

	cases := []struct {
		name      string
		ctx       func(t *testing.T) *security.RequestContext
		wantUser  string
		wantActor EventActor
		wantTxn   string
	}{
		{
			name:      "no request context is the platform",
			ctx:       func(*testing.T) *security.RequestContext { return nil },
			wantUser:  SystemUserId,
			wantActor: EventActorApiService,
		},
		{
			name: "no security context is the platform",
			ctx: func(*testing.T) *security.RequestContext {
				return security.NewRequestContext(context.Background(), nil, slog.Default(), nil, nil)
			},
			wantUser:  SystemUserId,
			wantActor: EventActorApiService,
		},
		{
			name: "a human super admin is recorded with their user id",
			ctx: func(t *testing.T) *security.RequestContext {
				return txTestContext(t, traced, `{"UserId":"`+txTestUserId+`","Roles":["super_admin"]}`)
			},
			wantUser:  txTestUserId,
			wantActor: EventActorSuperAdmin,
			wantTxn:   traceId.String(),
		},
		{
			name: "the server-internal admin is the platform",
			ctx: func(*testing.T) *security.RequestContext {
				return security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
			},
			wantUser:  SystemUserId,
			wantActor: EventActorApiService,
		},
		{
			name: "a tenant user is recorded with their id and the request trace id",
			ctx: func(t *testing.T) *security.RequestContext {
				return txTestContext(t, traced, `{"TenantId":"t1","UserId":"`+txTestUserId+`","Roles":["tenant_admin"]}`)
			},
			wantUser:  txTestUserId,
			wantActor: EventActorUiService,
			wantTxn:   traceId.String(),
		},
		{
			name: "a user id that is not a uuid is dropped",
			ctx: func(t *testing.T) *security.RequestContext {
				return txTestContext(t, context.Background(), `{"TenantId":"t1","UserId":"api-key-user","Roles":["tenant_admin"]}`)
			},
			wantUser:  "",
			wantActor: EventActorUiService,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tx, mock := txTestTx(t)
			mock.ExpectExec(regexp.QuoteMeta(setTxAuditContextQuery)).
				WithArgs(tc.wantUser, string(tc.wantActor), tc.wantTxn).
				WillReturnResult(sqlmock.NewResult(0, 0))

			require.NoError(t, SetTxAuditContext(tx, tc.ctx(t)))
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("a failed statement is returned wrapped", func(t *testing.T) {
		tx, mock := txTestTx(t)
		boom := errors.New("boom")
		mock.ExpectExec(regexp.QuoteMeta(setTxAuditContextQuery)).WillReturnError(boom)

		err := SetTxAuditContext(tx, nil)
		require.ErrorIs(t, err, boom)
		assert.ErrorContains(t, err, "set transaction audit context")
	})
}

func TestSkipTxAudit(t *testing.T) {
	t.Run("sets the skip flag for the transaction", func(t *testing.T) {
		tx, mock := txTestTx(t)
		mock.ExpectExec(regexp.QuoteMeta(`SELECT set_config('nudgebee.audit_skip', 'true', true)`)).
			WithoutArgs().
			WillReturnResult(sqlmock.NewResult(0, 0))

		require.NoError(t, SkipTxAudit(tx))
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a failed statement is returned wrapped", func(t *testing.T) {
		tx, mock := txTestTx(t)
		boom := errors.New("boom")
		mock.ExpectExec(regexp.QuoteMeta(skipTxAuditQuery)).WillReturnError(boom)

		err := SkipTxAudit(tx)
		require.ErrorIs(t, err, boom)
		assert.ErrorContains(t, err, "skip transaction audit")
	})
}
