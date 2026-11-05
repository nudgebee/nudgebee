package common

import (
	"context"
	"testing"

	"nudgebee/services/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type notificationTestKey struct{}

func TestMqPublishNotificationIsPersistent(t *testing.T) {
	origPublish := mqPublish
	t.Cleanup(func() { mqPublish = origPublish })

	var exchange, queue string
	var body any
	options := mqPublishOptions{}
	mqPublish = func(e string, q string, message any, opts ...MqPublishOption) error {
		exchange, queue, body = e, q, message
		for _, opt := range opts {
			opt(&options)
		}
		return nil
	}

	ctx := context.WithValue(context.Background(), notificationTestKey{}, "request")
	require.NoError(t, MqPublishNotification(ctx, "alert"))

	assert.NotEmpty(t, exchange)
	assert.Equal(t, config.Config.RabbitMqNotificationsExchange, exchange)
	assert.NotEmpty(t, queue)
	assert.Equal(t, config.Config.RabbitMqNotificationsQueue, queue)
	assert.Equal(t, "alert", body)
	assert.True(t, options.PersistentDelivery)
	assert.Equal(t, ctx, options.Ctx)
}
