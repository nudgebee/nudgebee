package k8s_upgrade

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

const (
	clusterAccount = "11111111-1111-1111-1111-111111111111"
	linkedAccount  = "22222222-2222-2222-2222-222222222222"
	upgradeKey     = "upgrade:Execute"
)

// clusterWithLinkedAccount answers getCloudAccountAttributes' two queries: an
// EKS cluster whose provider account number resolves to linkedAccount.
func clusterWithLinkedAccount(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}, nil
	})
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })
	mock.ExpectQuery("from\\s+cloud_account_attrs").WithArgs(clusterAccount).
		WillReturnRows(sqlmock.NewRows([]string{"name", "value"}).
			AddRow("k8s_provider", "EKS").
			AddRow("k8s_provider_account_number", "123456789012").
			AddRow("k8s_provider_cluster_name", "shop"))
	mock.ExpectQuery("select ca.id from cloud_accounts ca").WithArgs("123456789012", clusterAccount).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(linkedAccount))
	return mock
}

func requestAs(t *testing.T, context_ string) *security.RequestContext {
	t.Helper()
	var sc security.SecurityContext
	if err := json.Unmarshal([]byte(`{"TenantId":"tenant-1","UserId":"u1",`+context_+`}`), &sc); err != nil {
		t.Fatal(err)
	}
	ctx := security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
	ctx.SetActionPermission(upgradeKey)
	return ctx
}

const clusterAdminOnly = `"AccountIds":["` + clusterAccount + `","` + linkedAccount + `"],"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + clusterAccount + `"]}`

// The load-balancer and node-group checks run CLI commands with the cluster's
// linked cloud account (resolved from its k8s_provider_account_number). Access to
// the cluster's account used to be enough to use that one too; it is now handed
// to the checks only when the caller may read the cloud account as well (a
// built-in role there, or a cloud Read or Write grant there), and otherwise
// marked as withheld so the checks can say what they skipped. The action's own
// grant (upgrade:Execute, clusters:Read) is about the cluster, so it never
// reaches the cloud account, bound there or tenant-wide.
func TestCloudAccountAttributesNeedTheLinkedAccount(t *testing.T) {
	both := `"AccountIds":["` + clusterAccount + `","` + linkedAccount + `"]`
	clusterGrant := `"` + clusterAccount + `":{"` + upgradeKey + `":true}`
	cases := []struct {
		name    string
		context string
		linked  bool // cloud_account_id is resolved
	}{
		{"account admin of the cluster only", clusterAdminOnly, false},
		{"account admin of both accounts", both + `,"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + clusterAccount + `","` + linkedAccount + `"]}`, true},
		{"grant bound to the cluster only", both + `,"Roles":[],"ScopedCustomPermissions":{` + clusterGrant + `}`, false},
		{"the action's grant bound to both accounts", both + `,"Roles":[],"ScopedCustomPermissions":{` + clusterGrant + `,"` + linkedAccount + `":{"` + upgradeKey + `":true}}`, false},
		{"tenant-wide grant for the action", both + `,"Roles":[],"CustomPermissions":{"` + upgradeKey + `":true}`, false},
		{"cloud read grant bound to the cloud account", both + `,"Roles":[],"ScopedCustomPermissions":{` + clusterGrant + `,"` + linkedAccount + `":{"cloud:Read":true}}`, true},
		{"cloud write grant bound to the cloud account", both + `,"Roles":[],"ScopedCustomPermissions":{` + clusterGrant + `,"` + linkedAccount + `":{"cloud:Write":true}}`, true},
		{"cloud read grant bound to the cluster", both + `,"Roles":[],"ScopedCustomPermissions":{"` + clusterAccount + `":{"` + upgradeKey + `":true,"cloud:Read":true}}`, false},
		{"tenant-wide cloud read grant", both + `,"Roles":[],"ScopedCustomPermissions":{` + clusterGrant + `},"CustomPermissions":{"cloud:Read":true}`, true},
		{"tenant admin", both + `,"Roles":["tenant_admin"]`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := clusterWithLinkedAccount(t)

			attributes, err := getCloudAccountAttributes(requestAs(t, tc.context), clusterAccount)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := attributes["cloud_account_id"]
			if ok != tc.linked || (ok && got != linkedAccount) {
				t.Errorf("cloud_account_id = %q (present %v), want present %v", got, ok, tc.linked)
			}
			if withheld := attributes[cloudAccountWithheldAttr] != ""; withheld == tc.linked {
				t.Errorf("%s = %q, want set only when the linked account is withheld", cloudAccountWithheldAttr, attributes[cloudAccountWithheldAttr])
			}
			if attributes["k8s_provider_cluster_name"] != "shop" {
				t.Errorf("the cluster's own attributes are kept: %v", attributes)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}

// A node-group check that skipped the linked account says so, rather than the
// generic "not available" an unconfigured cluster gets.
func TestNodeGroupCheckNamesTheWithheldLinkedAccount(t *testing.T) {
	clusterWithLinkedAccount(t)

	_, err := performNodeGroupConfigurationCheck(requestAs(t, clusterAdminOnly), HealthCheckRequest{AccountID: clusterAccount})

	if err == nil || !strings.Contains(err.Error(), linkedCloudAccountNotReadable) {
		t.Fatalf("err = %v, want it to say %q", err, linkedCloudAccountNotReadable)
	}
}
