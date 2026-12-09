package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/knowledge_graph/core"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNodeRoleWriteStatus(t *testing.T) {
	cases := map[error]int{
		core.ErrNodeRoleNotFound:                                404,
		core.ErrNodeRoleForbidden:                               403,
		core.ErrNodeRoleNotTarget:                               400,
		fmt.Errorf("%w: unknown role", core.ErrNodeRoleInvalid): 400,
		fmt.Errorf("lock nodes: connection reset"):              500,
	}
	for err, want := range cases {
		assert.Equal(t, want, nodeRoleWriteStatus(err), err.Error())
	}
}

// The UI offers exactly what the server accepts.
func TestNodeRoleVocabulary(t *testing.T) {
	raw, err := json.Marshal(nodeRoleVocabulary([]core.CustomNodeRole{{Value: "kafka-broker", Count: 3}}))
	require.NoError(t, err)
	var body struct {
		Roles           []core.NodeRoleDef    `json:"roles"`
		Custom          []core.CustomNodeRole `json:"custom"`
		MaxCustomLength int                   `json:"max_custom_length"`
		TargetNodeTypes []string              `json:"target_node_types"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, core.NodeRoles, body.Roles)
	assert.Equal(t, []core.CustomNodeRole{{Value: "kafka-broker", Count: 3}}, body.Custom)
	assert.Equal(t, core.MaxCustomNodeRoleLen, body.MaxCustomLength)
	assert.Contains(t, body.TargetNodeTypes, "Workload")
	assert.Contains(t, body.TargetNodeTypes, "ComputeInstance")
	assert.NotContains(t, body.TargetNodeTypes, "Namespace")

	// No custom roles is an empty list, never null.
	raw, err = json.Marshal(nodeRoleVocabulary(nil))
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"custom":[]`)
}

func TestHandleKgWriteNodeRole_RejectsMalformedRequests(t *testing.T) {
	for name, input := range map[string]map[string]any{
		"no request object": {},
		"no node id":        {"request": map[string]any{"role": "cache"}},
	} {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/rpc/kg", nil)
		handleKgWriteNodeRole(&ActionRequest{Action: ActionRequestAction{Name: "kg_upsert_node_role"}, Input: input}, c, nil, nil, nil, true)
		assert.Equal(t, 400, rec.Code, name)
	}
}
