package site24x7client

import (
	"context"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLiveSite24x7 runs against a real Site24x7 account. It is skipped unless
// S247_LIVE_DC, S247_LIVE_CLIENT_ID and S247_LIVE_CLIENT_SECRET are set
// (S247_LIVE_MONITOR_ID optionally names a server monitor to read).
func TestLiveSite24x7(t *testing.T) {
	dc, id, secret := os.Getenv("S247_LIVE_DC"), os.Getenv("S247_LIVE_CLIENT_ID"), os.Getenv("S247_LIVE_CLIENT_SECRET")
	if dc == "" || id == "" || secret == "" {
		t.Skip("set S247_LIVE_DC, S247_LIVE_CLIENT_ID and S247_LIVE_CLIENT_SECRET to run against a live account")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	newClient := func(cfg Config) *Client {
		c, err := NewWith(cfg, http.DefaultClient, NewTokens(http.DefaultClient, nil, nil))
		require.NoError(t, err)
		return c
	}
	good := Config{IntegrationID: "live", DataCenter: dc, ClientID: id, ClientSecret: secret}

	t.Run("valid client", func(t *testing.T) {
		c := newClient(good)
		n, err := c.ListMonitors(ctx)
		require.NoError(t, err)
		t.Logf("monitors: %d", n)
		require.NoError(t, c.CurrentStatus(ctx))
		if monitor := os.Getenv("S247_LIVE_MONITOR_ID"); monitor != "" {
			series, err := c.Performance(ctx, monitor, time.Now().Add(-24*time.Hour), time.Now())
			require.NoError(t, err)
			for _, s := range series {
				t.Logf("%s: %d points, last %v", s.Chart, len(s.Points), s.Points[len(s.Points)-1])
			}
			alarms, err := c.Alarms(ctx, monitor)
			require.NoError(t, err)
			t.Logf("alarms in 24 h: %d", len(alarms))
		}
	})

	t.Run("wrong secret", func(t *testing.T) {
		bad := good
		bad.ClientSecret = "wrong-" + secret[:4]
		_, err := newClient(bad).ListMonitors(ctx)
		require.Error(t, err)
		t.Logf("advice: %v", err)
		assert.True(t, errors.Is(err, ErrCredentials), "%v", err)
	})

	t.Run("client from another data centre", func(t *testing.T) {
		other := good
		other.DataCenter = "us"
		if dc == "us" {
			other.DataCenter = "eu"
		}
		_, err := newClient(other).ListMonitors(ctx)
		require.Error(t, err)
		t.Logf("advice: %v", err)
	})
}
