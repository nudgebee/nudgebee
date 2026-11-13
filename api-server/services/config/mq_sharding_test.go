package config

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMqSharding(t *testing.T) {
	defaults := map[string]int{MqShardingEventEnrich: 2}

	t.Run("empty means no sharding", func(t *testing.T) {
		for _, raw := range []string{"", "  ", "{}"} {
			got, err := ParseMqSharding(raw, defaults)
			require.NoError(t, err, raw)
			assert.Empty(t, got, raw)
		}
	})

	t.Run("defaults filled in", func(t *testing.T) {
		got, err := ParseMqSharding(`{"event_enrich":{"dedicated":["t1"]}}`, defaults)
		require.NoError(t, err)
		assert.Equal(t, MqShardSpec{Shards: 1, Dedicated: []string{"t1"}, DedicatedWorkers: 2, SharedWorkers: 2}, got[MqShardingEventEnrich])
	})

	t.Run("shared workers default to today's split across shards", func(t *testing.T) {
		for _, c := range []struct{ conc, shards, want int }{{2, 1, 2}, {2, 4, 1}, {4, 3, 2}, {5, 2, 3}} {
			got, err := ParseMqSharding(fmt.Sprintf(`{"event_enrich":{"shards":%d}}`, c.shards), map[string]int{MqShardingEventEnrich: c.conc})
			require.NoError(t, err)
			assert.Equal(t, c.want, got[MqShardingEventEnrich].SharedWorkers, "concurrency %d, shards %d", c.conc, c.shards)
			assert.Equal(t, c.conc, got[MqShardingEventEnrich].DedicatedWorkers)
		}
	})

	t.Run("full spec", func(t *testing.T) {
		got, err := ParseMqSharding(`{"event_enrich":{"shards":2,"dedicated":["t1"],"dedicated_workers":4,"shared_workers":3,"retired_shards":4,"retired_dedicated":["t0"]}}`, defaults)
		require.NoError(t, err)
		assert.Equal(t, MqShardSpec{Shards: 2, Dedicated: []string{"t1"}, DedicatedWorkers: 4, SharedWorkers: 3, RetiredShards: 4, RetiredDedicated: []string{"t0"}}, got[MqShardingEventEnrich])
	})

	invalid := map[string]string{
		"malformed":                  `{"event_enrich":`,
		"unknown queue":              `{"notifications":{"shards":2}}`,
		"unknown field":              `{"event_enrich":{"shard":2}}`,
		"negative shards":            `{"event_enrich":{"shards":-1}}`,
		"negative workers":           `{"event_enrich":{"shared_workers":-1}}`,
		"negative dedicated workers": `{"event_enrich":{"dedicated_workers":-2}}`,
		"retired not above shards":   `{"event_enrich":{"shards":2,"retired_shards":2}}`,
		"negative retired":           `{"event_enrich":{"retired_shards":-1}}`,
		"tenant in both lists":       `{"event_enrich":{"dedicated":["t1"],"retired_dedicated":["t1"]}}`,
		"duplicate tenant":           `{"event_enrich":{"dedicated":["t1","t1"]}}`,
		"empty tenant":               `{"event_enrich":{"dedicated":[""]}}`,
		"tenant with a dot":          `{"event_enrich":{"dedicated":["a.b"]}}`,
	}
	for name, raw := range invalid {
		t.Run("invalid: "+name, func(t *testing.T) {
			_, err := ParseMqSharding(raw, defaults)
			assert.Error(t, err)
		})
	}
}

func TestCheckMqShardWorkers(t *testing.T) {
	spec := MqShardSpec{Shards: 2, SharedWorkers: 2, Dedicated: []string{"t1"}, DedicatedWorkers: 4, RetiredShards: 3, RetiredDedicated: []string{"t0"}}
	// legacy 2 + 2*2 shared + 4 dedicated + 1 retired shard + 1 retired tenant
	assert.Equal(t, 12, MqShardWorkers(spec, 2))

	specs := map[string]MqShardSpec{MqShardingEventEnrich: spec}
	legacy := map[string]int{MqShardingEventEnrich: 2}
	assert.NoError(t, CheckMqShardWorkers(specs, legacy, 20))
	assert.Error(t, CheckMqShardWorkers(specs, legacy, 12))
	assert.NoError(t, CheckMqShardWorkers(specs, legacy, 0), "unknown pool size is not checked")
}
