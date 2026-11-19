package workflow

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	commonv1 "go.temporal.io/api/common/v1"
)

// Golden keys shared with the other services' rotation tests.
var (
	rotationKeyA = mustHex("1111111111111111111111111111111111111111111111111111111111111111")
	rotationKeyB = mustHex("2222222222222222222222222222222222222222222222222222222222222222")
)

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// countDecodes swaps an in-memory counter into c and returns a function that
// reads temporal_payload_decoded totals by key_id.
func countDecodes(t *testing.T, c *EncryptionCodec) func() map[string]int64 {
	t.Helper()
	reader := metric.NewManualReader()
	counter, err := metric.NewMeterProvider(metric.WithReader(reader)).Meter("test").Int64Counter("temporal_payload_decoded")
	require.NoError(t, err)
	c.decoded = counter
	return func() map[string]int64 {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		totals := map[string]int64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok {
					continue
				}
				for _, dp := range sum.DataPoints {
					id, _ := dp.Attributes.Value("key_id")
					totals[id.AsString()] += dp.Value
				}
			}
		}
		return totals
	}
}

// Phase B config: KEY=B, PREVIOUS=A, named primary k2026b = B.
func phaseBCodec(t *testing.T) *EncryptionCodec {
	t.Helper()
	c, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyB, "k2026b": rotationKeyB}, "k2026b", rotationKeyA)
	require.NoError(t, err)
	return c
}

func TestEncryptionCodec_LegacyPayloadUnderPreviousKeyDecodes(t *testing.T) {
	// Written before the rotation: legacy slot, key A, no key-id.
	old, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyA}, "", nil)
	require.NoError(t, err)
	sealed, err := old.Encode([]*commonv1.Payload{newPayload(`{"v":"old"}`)})
	require.NoError(t, err)
	_, stamped := sealed[0].GetMetadata()[metadataKeyID]
	require.False(t, stamped)

	out, err := phaseBCodec(t).Decode(sealed)
	require.NoError(t, err)
	assert.Equal(t, []byte(`{"v":"old"}`), out[0].GetData())

	// Without PREVIOUS, KEY=B alone cannot open it.
	keyBOnly, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyB}, "", nil)
	require.NoError(t, err)
	_, err = keyBOnly.Decode(sealed)
	assert.Error(t, err)
}

func TestEncryptionCodec_NamedPrimaryStampsKeyID(t *testing.T) {
	c := phaseBCodec(t)
	sealed, err := c.Encode([]*commonv1.Payload{newPayload(`{"v":"new"}`)})
	require.NoError(t, err)
	assert.Equal(t, "k2026b", string(sealed[0].GetMetadata()[metadataKeyID]))

	out, err := c.Decode(sealed)
	require.NoError(t, err)
	assert.Equal(t, []byte(`{"v":"new"}`), out[0].GetData())
}

func TestEncryptionCodec_PreviousKeyNeedsLegacyKey(t *testing.T) {
	_, err := NewEncryptionCodec(map[string][]byte{"k2026b": rotationKeyB}, "k2026b", rotationKeyA)
	assert.Error(t, err)
}

func TestEncryptionCodec_DecodeCountsPerKeyID(t *testing.T) {
	c := phaseBCodec(t)
	read := countDecodes(t, c)

	old, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyA}, "", nil)
	require.NoError(t, err)
	legacy, err := old.Encode([]*commonv1.Payload{newPayload(`{"a":1}`)})
	require.NoError(t, err)
	named, err := c.Encode([]*commonv1.Payload{newPayload(`{"b":1}`), newPayload(`{"b":2}`)})
	require.NoError(t, err)

	_, err = c.Decode(legacy)
	require.NoError(t, err)
	_, err = c.Decode(named)
	require.NoError(t, err)
	// Unencrypted payloads pass through and are not counted.
	_, err = c.Decode([]*commonv1.Payload{newPayload(`{"plain":true}`)})
	require.NoError(t, err)

	assert.Equal(t, map[string]int64{"": 1, "k2026b": 2}, read())
}

func TestEncryptionCodec_Reseal(t *testing.T) {
	c := phaseBCodec(t)
	old, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyA}, "", nil)
	require.NoError(t, err)
	legacy, err := old.Encode([]*commonv1.Payload{newPayload(`{"a":1}`)})
	require.NoError(t, err)

	require.True(t, c.NeedsReseal(legacy[0]))
	require.True(t, c.NeedsReseal(newPayload(`{"plain":true}`)))

	resealed, err := c.Reseal(legacy[0])
	require.NoError(t, err)
	assert.Equal(t, "k2026b", string(resealed.GetMetadata()[metadataKeyID]))
	assert.False(t, c.NeedsReseal(resealed))

	// A codec that holds only the new named key reads it: A is no longer needed.
	newOnly, err := NewEncryptionCodec(map[string][]byte{"k2026b": rotationKeyB}, "k2026b", nil)
	require.NoError(t, err)
	out, err := newOnly.Decode([]*commonv1.Payload{resealed})
	require.NoError(t, err)
	assert.Equal(t, []byte(`{"a":1}`), out[0].GetData())
}

// KEY/PREVIOUS-only rotation (no named primary): KEY=B, PREVIOUS=A, primary "".
// Payloads under A and under B both carry no key-id, so NeedsReseal must tell
// them apart by trying B alone, and the decode counter must say which key opened.
func TestEncryptionCodec_LegacyOnlyRotationResealsPreviousKeyPayloads(t *testing.T) {
	c, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyB}, "", rotationKeyA)
	require.NoError(t, err)

	old, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyA}, "", nil)
	require.NoError(t, err)
	underA, err := old.Encode([]*commonv1.Payload{newPayload(`{"a":1}`)})
	require.NoError(t, err)
	underB, err := c.Encode([]*commonv1.Payload{newPayload(`{"b":1}`)})
	require.NoError(t, err)

	assert.True(t, c.NeedsReseal(underA[0]))
	assert.False(t, c.NeedsReseal(underB[0]))

	resealed, err := c.Reseal(underA[0])
	require.NoError(t, err)
	assert.False(t, c.NeedsReseal(resealed))

	// Once PREVIOUS is dropped, the resealed payload still opens.
	bOnly, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyB}, "", nil)
	require.NoError(t, err)
	out, err := bOnly.Decode([]*commonv1.Payload{resealed})
	require.NoError(t, err)
	assert.Equal(t, []byte(`{"a":1}`), out[0].GetData())
}

func TestEncryptionCodec_DecodeMarksPreviousKeyOpens(t *testing.T) {
	c, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyB}, "", rotationKeyA)
	require.NoError(t, err)
	reader := metric.NewManualReader()
	counter, err := metric.NewMeterProvider(metric.WithReader(reader)).Meter("test").Int64Counter("temporal_payload_decoded")
	require.NoError(t, err)
	c.decoded = counter

	old, err := NewEncryptionCodec(map[string][]byte{"": rotationKeyA}, "", nil)
	require.NoError(t, err)
	underA, err := old.Encode([]*commonv1.Payload{newPayload(`{"a":1}`)})
	require.NoError(t, err)
	underB, err := c.Encode([]*commonv1.Payload{newPayload(`{"b":1}`)})
	require.NoError(t, err)
	_, err = c.Decode(append(underA, underB...))
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	byPrevious := map[bool]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				prev, _ := dp.Attributes.Value("previous")
				byPrevious[prev.AsBool()] += dp.Value
			}
		}
	}
	assert.Equal(t, map[bool]int64{true: 1, false: 1}, byPrevious)
}
