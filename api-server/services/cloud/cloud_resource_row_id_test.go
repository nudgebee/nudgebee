package cloud

import (
	"testing"

	"nudgebee/services/eventrule/playbooks"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The card names the inventory row it describes, so the event can be linked to
// that row; a card read from the provider's API has no row and says nothing.
func TestBuildCloudResourceResponseCarriesRowId(t *testing.T) {
	resp := buildCloudResourceResponse([]Resource{{Id: "i-0abc", ServiceName: "AmazonEC2", RowId: "row-1"}}, map[string]any{})
	labels := resp.(playbooks.PlaybookActionResponseLabelExtractor).ExtractLabels()
	assert.Equal(t, "row-1", labels["resource_row_id"])

	resp = buildCloudResourceResponse([]Resource{{Id: "i-0abc", ServiceName: "AmazonEC2"}}, map[string]any{})
	labels = resp.(playbooks.PlaybookActionResponseLabelExtractor).ExtractLabels()
	_, ok := labels["resource_row_id"]
	require.False(t, ok)
}
