package account

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The EventBridge / Event Grid onboarding URLs carry the account's event-ingest
// token (minting it when missing). They used to check only that the account was
// the tenant's, so an admin of one account could fetch another's token.
func TestOnboardEventUrlsRequireTheAccount(t *testing.T) {
	const (
		own   = "11111111-1111-1111-1111-111111111111"
		other = "22222222-2222-2222-2222-222222222222"
	)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"tenant-1","UserId":"u1","AccountIds":["`+own+`","`+other+`"],
		"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["`+own+`"]}}`), &sc))
	ctx := security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
	refused := func(err error) bool {
		var e common.Error
		return errors.As(err, &e) && e.Code == 403
	}
	urls := map[string]func(accountId string) error{
		"aws_get_onboard_eventbridge_url": func(accountId string) error {
			_, err := AwsEventBridgeOnboardUrl(ctx, AwsEventBridgeOnboardRequest{AccountId: accountId})
			return err
		},
		"azure_get_onboard_eventgrid_url": func(accountId string) error {
			_, err := AzureEventGridOnboardUrl(ctx, AzureEventGridOnboardRequest{AccountId: accountId})
			return err
		},
	}
	for name, call := range urls {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New() // no expectations: a refusal must come before any query
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
				return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}, nil
			})
			t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })

			err = call(other)
			assert.True(t, refused(err), "another account of the tenant: %v", err)
			assert.NoError(t, mock.ExpectationsWereMet())

			err = call(own)
			assert.False(t, refused(err), "the admin's own account passes the check: %v", err)
		})
	}
}
