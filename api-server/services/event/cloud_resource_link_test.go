package event

import (
	"errors"
	"regexp"
	"testing"

	"nudgebee/services/eventrule"
	"nudgebee/services/eventrule/playbooks"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	linkAccount = "22222222-2222-2222-2222-222222222222"
	linkRow     = "44444444-4444-4444-4444-444444444444"
)

func cloudResourceEvidence(labels map[string]any) []eventrule.PlaybookActionExecutionResponse {
	return []eventrule.PlaybookActionExecutionResponse{{
		ActionName: "cloud_resources",
		Response:   playbooks.NewPlaybookActionResponseJsonWithLabels(nil, map[string]any{}, nil, map[string]any{}, labels),
	}}
}

func noDB() (*sqlx.DB, error) { return nil, errors.New("the database must not be read") }

// The collector left these unlinked on purpose; the fallback must not undo it.
func TestLinkCloudResourceIdKeepsTheCollectorsRefusal(t *testing.T) {
	for _, outcome := range []string{"tie", "none"} {
		ev := &Event{AccountId: linkAccount, Labels: map[string]string{resourceLinkLabel: outcome}}
		linkCloudResourceIdWith(noDB, ev, cloudResourceEvidence(map[string]any{
			"resource_row_id": linkRow, "resource_id": "orders", "resource_service_name": "AmazonECS",
		}))
		assert.Empty(t, ev.CloudResourceId, outcome)
	}
}

// The card names the inventory row it was read from; that row is the link, and
// only if it belongs to the event's account.
func TestLinkCloudResourceIdLinksTheCardsRow(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id FROM cloud_resourses WHERE id = $1 AND account = $2")).
		WithArgs(linkRow, linkAccount).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(linkRow))

	ev := &Event{AccountId: linkAccount, Labels: map[string]string{resourceLinkLabel: "no_row"}}
	linkCloudResourceIdWith(func() (*sqlx.DB, error) { return sqlx.NewDb(db, "postgres"), nil }, ev, cloudResourceEvidence(map[string]any{
		"resource_row_id": linkRow, "resource_id": "i-0abc", "resource_arn": "", "resource_service_name": "AmazonEC2",
	}))
	assert.Equal(t, linkRow, ev.CloudResourceId)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// A card from the provider's API has no row id; the row is looked up within the
// card's own service, so a Systems Manager or cost row with the same id is not it.
func TestLinkCloudResourceIdLooksUpWithinTheCardsService(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	mock.ExpectQuery(regexp.QuoteMeta("AND (($2 <> '' AND resourse_id = $2) OR ($3 <> '' AND arn = $3)) AND ($4 = '' OR lower(service_name) = lower($4))")).
		WithArgs(linkAccount, "i-0abc", "", "AmazonEC2").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(linkRow))

	ev := &Event{AccountId: linkAccount}
	linkCloudResourceIdWith(func() (*sqlx.DB, error) { return sqlx.NewDb(db, "postgres"), nil }, ev, cloudResourceEvidence(map[string]any{
		"resource_id": "i-0abc", "resource_arn": "", "resource_service_name": "AmazonEC2",
	}))
	assert.Equal(t, linkRow, ev.CloudResourceId)
	assert.NoError(t, mock.ExpectationsWereMet())
}
