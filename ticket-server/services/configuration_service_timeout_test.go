package services

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/tickets-server/models"
)

func TestValidateGitLabStopsAtContextDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				<-ctx.Done()
				_ = conn.Close()
			}()
		}
	}()

	start := time.Now()
	_, err = validateGitLabConfigurationAndReturnMetadata(ctx, models.TicketConfigurations{
		Tool:     "gitlab",
		URL:      "http://" + listener.Addr().String(),
		Password: "token",
	})

	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 5*time.Second)
}
