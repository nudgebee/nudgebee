package common

import (
	"context"
	"fmt"
	"testing"

	"nudgebee/services/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Golden cases for the tenant -> shard mapping. A port to another language
// (the Python k8s-agent consumers in a later phase) must produce these exactly,
// and changing them reshuffles every tenant on every install.
func TestMqShardIndexGolden(t *testing.T) {
	assert.Equal(t, 0, mqJumpHash(0, 10))
	assert.Equal(t, 6, mqJumpHash(1, 10))
	assert.Equal(t, 285, mqJumpHash(0xdeadbeef, 1000))
	assert.Equal(t, 520, mqJumpHash(256, 1024))

	cases := []struct {
		tenant string
		want   [4]int // shards = 1, 2, 4, 5
	}{
		{"", [4]int{0, 0, 0, 0}},
		{"tenant-a", [4]int{0, 1, 3, 3}},
		{"6f1c2d3e-4b5a-4978-8c9d-0e1f2a3b4c5d", [4]int{0, 0, 0, 4}},
	}
	for _, c := range cases {
		for i, n := range []int{1, 2, 4, 5} {
			assert.Equal(t, c.want[i], mqShardIndex(c.tenant, n), "tenant %q, %d shards", c.tenant, n)
		}
	}
}

func TestMqShardIndexMovesFewTenants(t *testing.T) {
	const tenants = 1000
	moved := 0
	for i := 0; i < tenants; i++ {
		id := fmt.Sprintf("tenant-%04d", i)
		before, after := mqShardIndex(id, 4), mqShardIndex(id, 5)
		if before != after {
			moved++
			assert.Equal(t, 4, after, "a tenant that moves must move to the new shard")
		}
	}
	// Expected 1/5 of tenants; allow for sampling noise.
	assert.InDelta(t, tenants/5, moved, 40)
}

func testShardSetup() MqShardSetup {
	return MqShardSetup{Logical: "event_enrich", Exchange: "event_enrich_exchange", Queue: "event_enrich", Workers: 2, Durable: true}
}

func TestNewMqShardStateQueues(t *testing.T) {
	t.Run("unsharded is the legacy queue only, at today's workers", func(t *testing.T) {
		st := newMqShardState(testShardSetup(), nil)
		assert.Equal(t, []MqShardQueue{{Name: "event_enrich", Kind: MqShardKindLegacy, Workers: 2}}, st.queues)
	})

	t.Run("sharded", func(t *testing.T) {
		st := newMqShardState(testShardSetup(), &config.MqShardSpec{
			Shards: 2, Dedicated: []string{"big"}, DedicatedWorkers: 4, SharedWorkers: 3,
			RetiredShards: 3, RetiredDedicated: []string{"old"},
		})
		assert.Equal(t, []MqShardQueue{
			{Name: "event_enrich", Kind: MqShardKindLegacy, Workers: 2},
			{Name: "event_enrich.shard-0", Kind: MqShardKindShared, Workers: 3},
			{Name: "event_enrich.shard-1", Kind: MqShardKindShared, Workers: 3},
			{Name: "event_enrich.t-big", Kind: MqShardKindDedicated, Workers: 4},
			{Name: "event_enrich.shard-2", Kind: MqShardKindShared, Workers: 1, Retired: true},
			{Name: "event_enrich.t-old", Kind: MqShardKindDedicated, Workers: 1, Retired: true},
		}, st.queues)
	})
}

func registerShardState(t *testing.T, st *mqShardState) {
	t.Helper()
	mqShardsMu.Lock()
	prev, had := mqShards[st.setup.Logical]
	mqShards[st.setup.Logical] = st
	mqShardsMu.Unlock()
	t.Cleanup(func() {
		mqShardsMu.Lock()
		defer mqShardsMu.Unlock()
		if had {
			mqShards[st.setup.Logical] = prev
		} else {
			delete(mqShards, st.setup.Logical)
		}
	})
}

func TestMqShardRoute(t *testing.T) {
	t.Run("not registered", func(t *testing.T) {
		assert.Equal(t, "event_enrich", MqShardRoute("nope", "event_enrich", "big"))
	})

	t.Run("unsharded", func(t *testing.T) {
		registerShardState(t, newMqShardState(testShardSetup(), nil))
		assert.Equal(t, "event_enrich", MqShardRoute("event_enrich", "event_enrich", "big"))
	})

	t.Run("sharded", func(t *testing.T) {
		st := newMqShardState(testShardSetup(), &config.MqShardSpec{
			Shards: 2, Dedicated: []string{"big"}, DedicatedWorkers: 4, SharedWorkers: 2,
			RetiredDedicated: []string{"old"},
		})
		registerShardState(t, st)

		// Nothing declared yet: every tenant falls back to the legacy queue.
		assert.Equal(t, "event_enrich", MqShardRoute("event_enrich", "event_enrich", "big"))
		assert.Equal(t, "event_enrich", MqShardRoute("event_enrich", "event_enrich", "tenant-a"))

		for _, name := range []string{"event_enrich.shard-0", "event_enrich.shard-1", "event_enrich.t-big"} {
			st.setDeclared(name, true)
		}
		assert.Equal(t, "event_enrich.t-big", MqShardRoute("event_enrich", "event_enrich", "big"))
		assert.Equal(t, "event_enrich.shard-1", MqShardRoute("event_enrich", "event_enrich", "tenant-a"))
		assert.Equal(t, "event_enrich.shard-0", MqShardRoute("event_enrich", "event_enrich", ""))
		// A retired tenant is hashed like any other.
		assert.Equal(t, fmt.Sprintf("event_enrich.shard-%d", mqShardIndex("old", 2)), MqShardRoute("event_enrich", "event_enrich", "old"))

		// A failed declare sends that queue's tenants back to legacy.
		st.setDeclared("event_enrich.shard-1", false)
		assert.Equal(t, "event_enrich", MqShardRoute("event_enrich", "event_enrich", "tenant-a"))

		// A different routing key on the same exchange is never rewritten.
		assert.Equal(t, "something_else", MqShardRoute("event_enrich", "something_else", "big"))
	})
}

func TestWithMqShardQueue(t *testing.T) {
	_, ok := MqShardQueueFrom(context.Background())
	require.False(t, ok)
	q := MqShardQueue{Name: "event_enrich.t-big", Kind: MqShardKindDedicated, Workers: 4}
	got, ok := MqShardQueueFrom(WithMqShardQueue(context.Background(), q))
	require.True(t, ok)
	assert.Equal(t, q, got)
}
