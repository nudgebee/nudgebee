package optimizer

import (
	"errors"
	"net/http"
	"testing"

	"nudgebee/runbook/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateFrequency(t *testing.T) {
	for _, valid := range []string{"0 20 * * *", "0 20  * * *", "*/15 * * * *", "@daily"} {
		assert.NoError(t, validateFrequency(valid), valid)
	}

	for _, invalid := range []string{"abc def ghi jkl mno", "99 99 99 99 99", "0 0 L * *", "0 0 * * 1#2", "H * * * *", "TZ=UTC 0 9 * * *", "* * * * * *"} {
		t.Run(invalid, func(t *testing.T) {
			err := validateFrequency(invalid)
			require.Error(t, err)

			var commonErr common.Error
			require.True(t, errors.As(err, &commonErr))
			assert.Equal(t, http.StatusBadRequest, commonErr.Code)
			assert.Contains(t, commonErr.Message, "Invalid cron expression")
			assert.NotContains(t, commonErr.Message, "strconv")
			assert.NotContains(t, commonErr.Message, "Failed to parse")
		})
	}
}
