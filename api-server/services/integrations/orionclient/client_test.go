package orionclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #44106. Users can write their own SWQL, and the integration's login can read
// the credentials SolarWinds stores. Every case below is a real column or table
// from a live SolarWinds Platform 2026.4.0 schema.
func TestRefuseCredentialReads(t *testing.T) {
	refused := map[string]string{
		"SNMP write community":          "SELECT TOP 1 RWCommunity FROM Orion.Nodes",
		"lower case":                    "select top 1 rwcommunity from orion.nodes",
		"dotted alias":                  "SELECT TOP 1 n.Community FROM Orion.Nodes n",
		"bracketed":                     "SELECT TOP 1 [WebCommunityString] FROM Orion.Nodes",
		"quoted":                        `SELECT TOP 1 "CommunityReadWrite" FROM Cirrus.Nodes`,
		"navigation property":           "SELECT TOP 1 c.Node.RWCommunity FROM Orion.CPULoad c",
		"credential store":              "SELECT TOP 1 Name FROM Orion.Credential",
		"SNMPv3 privacy key":            "SELECT TOP 1 RWPrivacyKey FROM Orion.SNMPv3Credentials",
		"SNMPv3 authentication key":     "SELECT TOP 1 AuthenticationKey FROM Orion.SNMPv3Credentials",
		"NCM SNMP auth password":        "SELECT TOP 1 SNMPAuthPass FROM Cirrus.Nodes",
		"NCM SNMP privacy password":     "SELECT TOP 1 SNMPEncryptPass FROM Cirrus.Nodes",
		"NCM enable password":           "SELECT TOP 1 EnablePassword FROM Cirrus.NodeProperties",
		"NCM device configuration":      "SELECT TOP 1 Config FROM NCM.ConfigArchive",
		"DHCP failover shared secret":   "SELECT TOP 1 SharedSecret FROM IPAM.DHCPFailover",
		"Azure application secret":      "SELECT TOP 1 ApplicationSecretKey FROM Cortex.Orion.NetMan.CloudMonitoring.AzureMonitoringCredential",
		"agent access token":            "SELECT TOP 1 AccessToken FROM UamsClient.ClientRuntimeInfo",
		"Orion password hashes":         "SELECT TOP 1 PasswordHash, PasswordSalt FROM Orion.PasswordHistory",
		"alert-action credentials":      "SELECT PropertyName, PropertyValue FROM Orion.ActionsProperties",
		"action credentials, navigated": "SELECT a.Properties.PropertyValue FROM Orion.Actions a",
		"NCM global settings":           "SELECT SettingName, SettingValue FROM Cirrus.GlobalSettings",
		"APM component settings":        "SELECT Key, Value FROM Orion.APM.ComponentSetting",
	}
	for name, q := range refused {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, refuseCredentialReads(q), q)
		})
	}

	// Statements users and the query builders actually send, including columns
	// whose names merely resemble a secret.
	allowed := map[string]string{
		"node lookup":       "SELECT TOP 1 NodeID FROM Orion.Nodes",
		"cpu in cores":      "SELECT c.ObservationTimestamp AS nb_time, (c.AvgLoad / 100.0) * n.CPUCount AS nb_value FROM Orion.CPULoad c JOIN Orion.Nodes n ON c.NodeID = n.NodeID WHERE c.NodeID = 1",
		"bound identity":    "SELECT NodeID AS instance FROM Orion.Nodes WHERE SysName = @value",
		"entity catalogue":  "SELECT FullName FROM Metadata.Entity WHERE FullName LIKE 'Orion.%'",
		"interface traffic": "SELECT TOP 10 InterfaceID, InAveragebps, OutAveragebps FROM Orion.NPM.InterfaceTraffic",
		"passive mode":      "SELECT TOP 1 PassiveMode FROM Orion.IpSla.FtpConnectionInfo",
		"historical data":   "SELECT TOP 1 HasHistoricalData FROM Orion.HardwareHealth.HardwareItem",
		"display token":     "SELECT TOP 1 CategoryDisplayToken FROM Orion.Stacks.Participation",
		"log entries":       "SELECT TOP 10 MessageDateTime, Message, Level FROM Orion.OLM.LogEntry",
	}
	for name, q := range allowed {
		t.Run("allowed "+name, func(t *testing.T) {
			assert.NoError(t, refuseCredentialReads(q), q)
		})
	}
}

// A refused statement is never sent: the server sees nothing.
func TestQueryRefusesBeforeSending(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()

	_, err := Config{BaseURL: srv.URL}.Query(context.Background(), "SELECT TOP 1 RWCommunity FROM Orion.Nodes", nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing")
	assert.Equal(t, int32(0), atomic.LoadInt32(&hits))

	// An ordinary statement does go through.
	_, err = Config{BaseURL: srv.URL}.Query(context.Background(), "SELECT TOP 1 NodeID FROM Orion.Nodes", nil)
	require.NoError(t, err)
	assert.Equal(t, int32(1), atomic.LoadInt32(&hits))
}
