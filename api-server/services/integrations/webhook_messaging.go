package integrations

// webhookMessagingTypes are the one-way channel-webhook integration types (as
// opposed to OAuth bot installs).
var webhookMessagingTypes = map[string]bool{
	IntegrationMsTeamsWebhook:    true,
	IntegrationSlackWebhook:      true,
	IntegrationGoogleChatWebhook: true,
}

// IsWebhookMessagingIntegration reports whether name is a one-way channel
// webhook integration type.
func IsWebhookMessagingIntegration(name string) bool {
	return webhookMessagingTypes[name]
}

// messagingInstallTypes are the other integration types notifications-server
// reads, with the webhook types, as a tenant's messaging installations.
var messagingInstallTypes = map[string]bool{
	IntegrationSlack:           true,
	IntegrationMsTeams:         true,
	IntegrationDiscord:         true,
	IntegrationGoogleChatSpace: true,
}

// InvalidatesMessagingCache reports whether creating, deleting, enabling or
// disabling an integration of this type must drop notifications-server's cached
// messaging installations for the tenant. Without it, sends keep going to the
// old set until the cache expires. A new messaging type joins by being added to
// one of the maps above.
func InvalidatesMessagingCache(name string) bool {
	return webhookMessagingTypes[name] || messagingInstallTypes[name]
}
