package api

import (
	"testing"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func checkBlock(tool, query, expect string) string {
	return "## Root Cause\nsomething\n\n<confirming_check>\ntool: " + tool + "\nquery: " + query + "\nexpect: " + expect + "\n</confirming_check>\n"
}

func TestStripConfirmingCheckBlock(t *testing.T) {
	text := checkBlock("kubectl_execute", "kubectl get deploy x", "x replicas 0/3")
	stripped := stripConfirmingCheckBlock(text)
	assert.NotContains(t, stripped, "confirming_check")
	assert.Equal(t, "## Root Cause\nsomething", stripped)
	assert.Equal(t, "no block", stripConfirmingCheckBlock("no block"))
}

func TestStripInvestigationMessage(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	prev := core.PeekConversationDao()
	core.SetConversationDao(core.NewConversationDao(&common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}))
	t.Cleanup(func() { core.SetConversationDao(prev) })
	ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"account-1"})

	answer := checkBlock("kubectl_execute", "kubectl get deploy x", "x replicas 0/3") + "\n<change_plan>\nkind: source\n</change_plan>\n"
	stripped := stripConfirmingCheckBlock(stripChangePlanBlock(answer))
	mock.ExpectExec(`UPDATE llm_conversation_messages SET response = \$2`).
		WithArgs("message-1", "## Root Cause\nsomething", string(core.ConversationStatusCompleted), sqlmock.AnyArg(), true).
		WillReturnResult(sqlmock.NewResult(0, 1))
	stripInvestigationMessage(ctx, "message-1", answer, stripped)

	stripInvestigationMessage(ctx, "message-1", "## Root Cause\nsomething\n", "## Root Cause\nsomething")
	stripInvestigationMessage(ctx, "", answer, stripped)
	assert.NoError(t, mock.ExpectationsWereMet())
}
