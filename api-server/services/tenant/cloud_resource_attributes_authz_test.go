package tenant

import (
	"context"
	"strings"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const resourceOwnershipQuery = `SELECT count(*) FROM unnest($1::uuid[], $2::uuid[]) AS req(resource_id, account_id)
		 JOIN cloud_resourses cr ON cr.id = req.resource_id AND cr.account = req.account_id AND cr.tenant = $3::uuid`

const resourceAttributeUpsertQuery = `INSERT INTO cloud_resource_attributes (resource_id, account_id, name, value, labels, tenant_id)
			 VALUES ($1, $2, $3, $4, $5::jsonb, $6)
			 ON CONFLICT ON CONSTRAINT cloudresourceattributes_resourceid_source
			 DO UPDATE SET value = $4, last_seen_at = now()
			 WHERE cloud_resource_attributes.tenant_id = EXCLUDED.tenant_id`

// The account check covers only the caller-supplied account_id. The upsert
// conflicts on (resource_id, name), so a resource_id from another account or
// tenant must be refused before anything is written.
func TestUpsertCloudResourceAttributes_ResourceMustBelongToAccount(t *testing.T) {
	const (
		tenantId = "00000000-0000-0000-0000-00000000aa01"
		account  = "00000000-0000-0000-0000-00000000bb01"
		ownRes   = "00000000-0000-0000-0000-00000000cc01"
		otherRes = "00000000-0000-0000-0000-00000000cc02" // another account's or tenant's resource
	)
	sc := contextFor(t, `{"TenantId":"`+tenantId+`","UserId":"u1","AccountIds":["`+account+`"],"Roles":["tenant_admin"]}`)
	ctx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)

	item := func(resource string) CloudResourceAttributeItem {
		return CloudResourceAttributeItem{ResourceId: resource, AccountId: account, Name: "service.git.repo/c1", Value: "org/repo", Labels: "{}"}
	}

	t.Run("resource of another account or tenant is refused, nothing written", func(t *testing.T) {
		ffMockDB.ExpectQuery(resourceOwnershipQuery).
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), tenantId).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))

		_, err := UpsertCloudResourceAttributes(ctx, CloudResourceAttributesUpsertRequest{
			Objects: []CloudResourceAttributeItem{item(ownRes), item(otherRes)},
		})
		var apiErr common.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, 403, apiErr.Code)
		require.NoError(t, ffMockDB.ExpectationsWereMet())
	})

	t.Run("non-uuid resource id is refused without a query", func(t *testing.T) {
		_, err := UpsertCloudResourceAttributes(ctx, CloudResourceAttributesUpsertRequest{
			Objects: []CloudResourceAttributeItem{item("not-a-uuid")},
		})
		var apiErr common.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, 403, apiErr.Code)
		require.NoError(t, ffMockDB.ExpectationsWereMet())
	})

	t.Run("own resources are upserted; duplicate pairs counted once", func(t *testing.T) {
		ffMockDB.ExpectQuery(resourceOwnershipQuery).
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), tenantId).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		for range 2 {
			ffMockDB.ExpectExec(resourceAttributeUpsertQuery).
				WillReturnResult(sqlmock.NewResult(0, 1))
		}

		// Same resource in another case: one pair after canonicalising.
		second := item(strings.ToUpper(ownRes))
		second.Name = "service.git.branch/c1"
		resp, err := UpsertCloudResourceAttributes(ctx, CloudResourceAttributesUpsertRequest{
			Objects: []CloudResourceAttributeItem{item(ownRes), second},
		})
		require.NoError(t, err)
		assert.Equal(t, 2, resp.AffectedRows)
		require.NoError(t, ffMockDB.ExpectationsWereMet())
	})
}
