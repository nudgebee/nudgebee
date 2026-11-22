// Package site24x7client reads Site24x7's REST API with a Zoho Self Client's
// client_credentials grant. See docs/site24x7-integration-spec.md (PR 2).
package site24x7client

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
)

// DataCenter hosts. Fixed in code: Nudgebee never calls a host a user typed, so a
// connection cannot be pointed at an internal address.
type DataCenter struct {
	API      string // Site24x7 API base, ending in /api
	Accounts string // Zoho accounts host that mints tokens for it
}

var dataCenters = map[string]DataCenter{
	"us": {"https://www.site24x7.com/api", "https://accounts.zoho.com"},
	"eu": {"https://www.site24x7.eu/api", "https://accounts.zoho.eu"},
	"in": {"https://www.site24x7.in/api", "https://accounts.zoho.in"},
	"au": {"https://www.site24x7.net.au/api", "https://accounts.zoho.com.au"},
	"cn": {"https://www.site24x7.cn/api", "https://accounts.zoho.com.cn"},
	"jp": {"https://app.site24x7.jp/api", "https://accounts.zoho.jp"},
	"ca": {"https://www.site24x7.ca/api", "https://accounts.zohocloud.ca"},
	"uk": {"https://app.site24x7.uk/api", "https://accounts.zoho.uk"},
	"ae": {"https://app.site24x7.ae/api", "https://accounts.zoho.ae"},
	"sa": {"https://www.site24x7.sa/api", "https://accounts.zoho.sa"},
}

// DataCenterFor returns the hosts of a data-centre code.
func DataCenterFor(code string) (DataCenter, bool) {
	dc, ok := dataCenters[code]
	return dc, ok
}

// DataCenterCodes lists the codes in a stable order, for the form's enum.
func DataCenterCodes() []string {
	out := make([]string, 0, len(dataCenters))
	for k := range dataCenters {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Scopes are read-only: /monitors needs Admin.Read, the reports need Reports.Read.
const Scopes = "Site24x7.Admin.Read,Site24x7.Reports.Read"

// LogsScopes add Operations.Read, which AppLogs (/applog/*) needs: with Scopes
// alone it answers 401 (verified 2026-11-23). Logs ask for it on a token of their
// own, so a client that cannot be granted it loses logs only, never the monitor
// data and alert cards.
const LogsScopes = Scopes + ",Site24x7.Operations.Read"

// Config is one site24x7 integration's connection.
type Config struct {
	IntegrationID string
	DataCenter    string
	ClientID      string
	ClientSecret  string
	// Scopes asked for; empty means Scopes. A config with other scopes has its own
	// token, hold and cache keys.
	Scopes string
}

func (c Config) scopes() string {
	if c.Scopes == "" {
		return Scopes
	}
	return c.Scopes
}

// hash names the credentials without revealing them. It keys the token and the
// hold, so changing the secret starts both afresh. The default scopes leave the
// hash as it always was, so existing tokens and caches keep their keys.
func (c Config) hash() string {
	key := c.DataCenter + "\x00" + c.ClientID + "\x00" + c.ClientSecret
	if c.Scopes != "" && c.Scopes != Scopes {
		key += "\x00" + c.Scopes
	}
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:16])
}

// tokenKey is the shared-cache key of this config's access token.
func (c Config) tokenKey() string {
	return c.IntegrationID + ":" + c.hash()
}

// CacheKey names this connection and its credentials without revealing them, for
// caches that must start afresh when the secret changes.
func (c Config) CacheKey() string {
	return c.tokenKey()
}
