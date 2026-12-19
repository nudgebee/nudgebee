package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGithubAppLinkError(t *testing.T) {
	values := func(kv ...string) []IntegrationConfigValue {
		var out []IntegrationConfigValue
		for i := 0; i+1 < len(kv); i += 2 {
			out = append(out, IntegrationConfigValue{Name: kv[i], Value: kv[i+1]})
		}
		return out
	}
	linked := values("auth_type", "application", "password", "7", "username", "acme")
	ownApp := values("auth_type", "application", "app_id", "42", "private_key", "pem", "password", "7")

	cases := map[string]struct {
		requestType, storedType string
		stored, incoming        []IntegrationConfigValue
		refused                 bool
	}{
		"create with our app":                {"github", "", nil, values("auth_type", "application", "password", "7"), true},
		"create with an app id but no key":   {"github", "", nil, values("auth_type", "application", "app_id", "junk", "password", "7"), true},
		"create with a user token":           {"github", "", nil, values("auth_type", "token", "password", "ghp_x"), false},
		"create with own app":                {"github", "", nil, ownApp, false},
		"rename a linked row":                {"github", "github", linked, values("username", "acme"), false},
		"resend the linked id":               {"github", "github", linked, values("password", "7"), false},
		"swap the linked id":                 {"github", "github", linked, values("password", "8"), true},
		"token row flipped to our app":       {"github", "github", values("auth_type", "token", "password", "7"), values("auth_type", "application"), true},
		"own-app row loses its key":          {"github", "github", ownApp, values("app_id", "", "private_key", ""), true},
		"github row written as another type": {"jira", "github", linked, values("password", "8"), true},
		"other types are untouched":          {"jira", "jira", nil, values("password", "x"), false},
		"padded auth type":                   {"github", "", nil, values("auth_type", " application", "password", "7"), true},
		"padded field name":                  {"github", "", nil, values(" auth_type", "application", "password", "7"), true},
		"own app made of blanks":             {"github", "", nil, values("auth_type", "application", "app_id", " ", "private_key", " ", "password", "7"), true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := githubAppLinkError(tc.requestType, tc.storedType, tc.stored, tc.incoming)
			if tc.refused {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
