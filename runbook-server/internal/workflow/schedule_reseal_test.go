package workflow

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonv1 "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
)

// fakeSchedules holds each schedule's stored action, as Temporal would return
// it from Describe: args and memo as already-encoded payloads.
type fakeSchedules struct {
	client.ScheduleClient
	actions map[string]*client.ScheduleWorkflowAction
	order   []string
	updates map[string]int
}

func (f *fakeSchedules) List(context.Context, client.ScheduleListOptions) (client.ScheduleListIterator, error) {
	return &fakeIter{ids: f.order}, nil
}

func (f *fakeSchedules) GetHandle(_ context.Context, id string) client.ScheduleHandle {
	return &fakeHandle{f: f, id: id}
}

type fakeIter struct{ ids []string }

func (i *fakeIter) HasNext() bool { return len(i.ids) > 0 }
func (i *fakeIter) Next() (*client.ScheduleListEntry, error) {
	id := i.ids[0]
	i.ids = i.ids[1:]
	return &client.ScheduleListEntry{ID: id}, nil
}

type fakeHandle struct {
	client.ScheduleHandle
	f  *fakeSchedules
	id string
}

func (h *fakeHandle) Update(_ context.Context, opts client.ScheduleUpdateOptions) error {
	stored, ok := h.f.actions[h.id]
	if !ok {
		return errors.New("not found")
	}
	copied := *stored
	copied.Args = append([]any(nil), stored.Args...)
	copied.Memo = map[string]any{}
	for k, v := range stored.Memo {
		copied.Memo[k] = v
	}
	upd, err := opts.DoUpdate(client.ScheduleUpdateInput{
		Description: client.ScheduleDescription{Schedule: client.Schedule{Action: &copied}},
	})
	if errors.Is(err, temporal.ErrSkipScheduleUpdate) {
		return nil
	}
	if err != nil {
		return err
	}
	h.f.actions[h.id] = upd.Schedule.Action.(*client.ScheduleWorkflowAction)
	h.f.updates[h.id]++
	return nil
}

func sealOne(t *testing.T, c *EncryptionCodec, data string) *commonv1.Payload {
	t.Helper()
	out, err := c.Encode([]*commonv1.Payload{newPayload(data)})
	require.NoError(t, err)
	return out[0]
}

func TestScheduleResealer_ResealsEverySchedule(t *testing.T) {
	old, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyA}, "", nil)
	require.NoError(t, err)
	current := phaseBCodec(t)

	f := &fakeSchedules{
		updates: map[string]int{},
		order: []string{"cron-slo-execute", "template-sync", "system-state-cleanup", "auto_optimize_ao1",
			"workflow-schedule-wf1-0", "workflow-schedule-wf2-0", "workflow-schedule-gone-0"},
		actions: map[string]*client.ScheduleWorkflowAction{
			"cron-slo-execute":     {Args: []any{sealOne(t, old, `{"sys":1}`)}},
			"template-sync":        {Args: []any{sealOne(t, old, `{"tpl":1}`)}},
			"system-state-cleanup": {Args: []any{sealOne(t, old, `{"gc":1}`)}},
			// Auto Optimize: its boot sync leaves existing args untouched, so it
			// must be resealed like a tenant schedule.
			"auto_optimize_ao1": {Args: []any{sealOne(t, old, `{"ao":1}`)}},
			"workflow-schedule-wf1-0": {
				Args: []any{sealOne(t, old, `{"wf":1}`), sealOne(t, old, `{"inputs":1}`)},
				Memo: map[string]any{"version": sealOne(t, old, `"3"`)},
			},
			// Already under the primary key.
			"workflow-schedule-wf2-0": {Args: []any{sealOne(t, current, `{"wf":2}`)}},
		},
	}
	r := NewScheduleResealer(f, current)

	res, err := r.Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ScheduleResealResult{
		Scanned: 7, Resealed: 5, Unchanged: 1,
		Failed: 1, FailedIDs: []string{"workflow-schedule-gone-0"},
	}, res)
	assert.Equal(t, map[string]int{
		"cron-slo-execute": 1, "template-sync": 1, "system-state-cleanup": 1,
		"workflow-schedule-wf1-0": 1, "auto_optimize_ao1": 1,
	}, f.updates)

	// The resealed schedule carries k2026b and reads back with only key B.
	newOnly, err := NewEncryptionCodec(map[string][]byte{"k2026b": rotationKeyB}, "k2026b", nil)
	require.NoError(t, err)
	wf1 := f.actions["workflow-schedule-wf1-0"]
	for i, want := range []string{`{"wf":1}`, `{"inputs":1}`} {
		p := wf1.Args[i].(*commonv1.Payload)
		assert.Equal(t, "k2026b", string(p.GetMetadata()[metadataKeyID]))
		out, err := newOnly.Decode([]*commonv1.Payload{p})
		require.NoError(t, err)
		assert.Equal(t, []byte(want), out[0].GetData())
	}
	memo := wf1.Memo["version"].(*commonv1.Payload)
	assert.Equal(t, "k2026b", string(memo.GetMetadata()[metadataKeyID]))

	// System schedules are resealed too.
	assert.False(t, current.NeedsReseal(f.actions["cron-slo-execute"].Args[0].(*commonv1.Payload)))

	// Idempotent: a second pass changes nothing.
	f.order = []string{"workflow-schedule-wf1-0", "workflow-schedule-wf2-0"}
	res, err = r.Run(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ScheduleResealResult{Scanned: 2, Unchanged: 2}, res)
	assert.Equal(t, 1, f.updates["workflow-schedule-wf1-0"])
}
