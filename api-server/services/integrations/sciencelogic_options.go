package integrations

import (
	"context"
	"fmt"
	"strings"
	"time"

	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"
)

// The SL1 form's organization access cards load their choices through these:
// the organizations the SL1 user can see, and its Kubernetes clusters (each with
// its organization as Group, so a card lists only its organizations' clusters).
const (
	SL1OrganizationsAutogenFunc = "listSL1Organizations"
	SL1ClustersAutogenFunc      = "listSL1Clusters"

	sl1OptionsTimeout = 10 * time.Second
)

func listSL1Organizations(rctx *security.RequestContext, form map[string]any) (core.AutoGenResult, error) {
	cfg, msg, err := sl1OptionsConfig(rctx, form)
	if err != nil || msg != "" {
		return core.AutoGenResult{Message: msg}, err
	}
	ctx, cancel := context.WithTimeout(rctx.GetContext(), sl1OptionsTimeout)
	defer cancel()
	orgs, err := cfg.Organizations(ctx)
	if err != nil {
		return core.AutoGenResult{}, err
	}
	opts := make([]core.AutoGenOption, 0, len(orgs))
	for _, o := range orgs {
		opts = append(opts, core.AutoGenOption{Label: o.Name, Value: o.ID})
	}
	return core.AutoGenResult{Options: opts}, nil
}

func listSL1Clusters(rctx *security.RequestContext, form map[string]any) (core.AutoGenResult, error) {
	cfg, msg, err := sl1OptionsConfig(rctx, form)
	if err != nil || msg != "" {
		return core.AutoGenResult{Message: msg}, err
	}
	ctx, cancel := context.WithTimeout(rctx.GetContext(), sl1OptionsTimeout)
	defer cancel()
	clusters, err := cfg.KubernetesClusters(ctx)
	if err != nil {
		return core.AutoGenResult{}, err
	}
	opts := make([]core.AutoGenOption, 0, len(clusters))
	for _, c := range clusters {
		opts = append(opts, core.AutoGenOption{Label: c.Name, Value: c.ID, Group: c.OrgID})
	}
	return core.AutoGenResult{Options: opts}, nil
}

// sl1OptionsConfig decides how the form's choices are read, or returns a message
// saying why they can't be yet.
//
// Where a request goes is never taken from the form when SL1 is reached through
// a forager: that uses only the tenant's saved row (its owner account, links and
// datasource), so a form can't route a request through another account's
// forager. Before that row exists there is nothing to route through, so the
// choices load after the first save.
//
// Directly, the form's URL and login are used. Secrets the user did not re-type
// arrive empty (or as the edit form's mask) and are taken from the saved row
// only while the URL is the saved one, so a saved password is never sent to a
// new host. Like the Hive and Pinot suggestions, the URL check is the same
// shape check a save makes; there is no dial-time egress guard here.
func sl1OptionsConfig(rctx *security.RequestContext, form map[string]any) (sl1client.Config, string, error) {
	values := sl1FormValues(form)
	savedRow, saved, savedErr := sl1TenantIntegration(rctx)
	savedID := savedRow.Id

	if values[SL1ConnectionModeKey] == SL1ConnectionModeVMAgent {
		if savedErr != nil || saved[SL1ConnectionModeKey] != SL1ConnectionModeVMAgent {
			return sl1client.Config{}, "Through a forager, SL1 organizations and clusters load after the integration is saved.", nil
		}
		linked, err := sl1LinkedAccounts(savedID)
		if err != nil {
			return sl1client.Config{}, "", err
		}
		cfg, err := sl1ConfigFromValues(savedID, saved, linked)
		return cfg, "", err
	}

	rawURL := strings.TrimSpace(values[SL1URLKey])
	if rawURL == "" {
		return sl1client.Config{}, "Enter the SL1 URL to load SL1 organizations.", nil
	}
	if err := validateEgressURL(rawURL); err != nil {
		return sl1client.Config{}, "", fmt.Errorf("%s %w", SL1URLKey, err)
	}
	if savedErr == nil && sameSL1URL(rawURL, saved[SL1URLKey]) {
		for _, k := range []string{SL1PasswordKey, SL1APIKeyKey} {
			if values[k] == "" {
				values[k] = saved[k]
			}
		}
	}
	if values[SL1AuthTypeKey] == sl1client.AuthAPIKey {
		if sl1APIKey(values) == "" {
			return sl1client.Config{}, "Re-enter the SL1 API key to load SL1 organizations.", nil
		}
	} else if values[SL1PasswordKey] == "" {
		return sl1client.Config{}, "Re-enter the SL1 password to load SL1 organizations.", nil
	}
	sc := rctx.GetSecurityContext()
	if sc == nil || sc.GetTenantId() == "" {
		return sl1client.Config{}, "", fmt.Errorf("no tenant to load SL1 organizations for")
	}
	cfg := NewSL1Config("list:"+sc.GetTenantId(), values)
	cfg.Timeout = sl1OptionsTimeout
	return cfg, "", nil
}

// sl1FormValues flattens the form's values to strings. An untyped secret on the
// edit form is a mask of asterisks; it counts as empty.
func sl1FormValues(form map[string]any) map[string]string {
	values := make(map[string]string, len(form))
	for k, v := range form {
		var s string
		switch t := v.(type) {
		case string:
			s = strings.TrimSpace(t)
		case bool:
			s = fmt.Sprint(t)
		case nil:
		default:
			s = fmt.Sprint(t)
		}
		if s != "" && strings.Trim(s, "*") == "" {
			s = ""
		}
		values[k] = s
	}
	return values
}

func sameSL1URL(a, b string) bool {
	norm := func(s string) string { return strings.ToLower(strings.TrimRight(strings.TrimSpace(s), "/")) }
	return norm(a) != "" && norm(a) == norm(b)
}
