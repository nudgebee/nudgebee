package azure

import (
	"context"
	"fmt"
	"nudgebee/collector/cloud/providers"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCliDefaultSubscription(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"", ""},
		{"sub-a", "sub-a"},
		{"sub-a,sub-b", "sub-a"},
		{" sub-a , sub-b ", "sub-a"},
		{",sub-b", "sub-b"},
		{" , ", ""},
	} {
		if got := cliDefaultSubscription(tt.in); got != tt.want {
			t.Errorf("cliDefaultSubscription(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// strictAz is a stand-in `az` that, like the real CLI, rejects a comma-separated
// list in `az account set --subscription` and records the subscription it set.
func strictAz(t *testing.T, tenant, subscriptions string) string {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
  "login "*) mkdir -p "$AZURE_CONFIG_DIR/cache"; echo token > "$AZURE_CONFIG_DIR/cache/token" ;;
  "account set")
    case "$4" in
      *,*) echo "ERROR: The subscription of '$4' doesn't exist in cloud 'AzureCloud'." >&2; exit 1 ;;
    esac
    echo "$4" >> %[1]s/subscriptions.log ;;
esac
echo ok
`, dir)
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte(script), 0o755); err != nil {
		t.Fatalf("failed to write fake az: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AZURE_TENANT_ID", tenant)
	t.Setenv("AZURE_CLIENT_ID", "client")
	t.Setenv("AZURE_CLIENT_SECRET", "secret-1")
	t.Setenv("AZURE_SUBSCRIPTION_ID", subscriptions)
	t.Cleanup(func() {
		azureCliSessions.Range(func(key, _ any) bool {
			if strings.HasPrefix(key.(string), tenant+"/") {
				azureCliSessions.Delete(key)
			}
			return true
		})
	})
	return filepath.Join(dir, "subscriptions.log")
}

func readSubscriptionsLog(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no az account set call was recorded: %v", err)
	}
	return strings.Fields(string(data))
}

// An account with several subscriptions signs in with the first one as the CLI
// default instead of failing every command.
func TestExecuteCliCommand_MultipleSubscriptions(t *testing.T) {
	log := strictAz(t, "tenant-multi-sub", "sub-a,sub-b")
	ctx := providers.NewCloudProviderContext(context.Background())

	out, err := (&azureProvider{}).ExecuteCliCommand(ctx, providers.Account{}, "az group list")
	if err != nil {
		t.Fatalf("ExecuteCliCommand: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Errorf("output = %q, want ok", out)
	}
	if got := readSubscriptionsLog(t, log); len(got) != 1 || got[0] != "sub-a" {
		t.Errorf("az account set subscriptions = %v, want [sub-a]", got)
	}
}

func TestPrepareAzureCli_MultipleSubscriptions(t *testing.T) {
	log := strictAz(t, "tenant-multi-sub-v2", "sub-a,sub-b")
	ctx := providers.NewCloudProviderContext(context.Background())

	_, cleanup, err := prepareAzureCli(ctx, providers.Account{})
	if err != nil {
		t.Fatalf("prepareAzureCli: %v", err)
	}
	cleanup()
	if got := readSubscriptionsLog(t, log); len(got) != 1 || got[0] != "sub-a" {
		t.Errorf("az account set subscriptions = %v, want [sub-a]", got)
	}
}
