package recommendation

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAbandonedObservationDays(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    int
	}{
		{"window written by the producer", `{"window":"30 DAY","threshold":1000}`, 30},
		{"window wins over legacy duration", `{"window":"14 DAY","duration":7}`, 14},
		{"legacy duration only", `{"duration":21}`, 21},
		{"neither falls back to default", `{"threshold":5000}`, abandonedResourceObservationPeriodDaysDefault},
		{"unparseable window falls back to duration", `{"window":"DAY","duration":10}`, 10},
		{"zero window falls back to default", `{"window":"0 DAY"}`, abandonedResourceObservationPeriodDaysDefault},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var recData map[string]interface{}
			assert.NoError(t, json.Unmarshal([]byte(tc.payload), &recData))
			assert.Equal(t, tc.want, abandonedObservationDays(recData))
		})
	}
}
