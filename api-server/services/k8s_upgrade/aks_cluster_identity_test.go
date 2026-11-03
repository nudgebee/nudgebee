package k8s_upgrade

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"nudgebee/services/security"
)

const testAKSResourceID = "/subscriptions/00000000-0000-0000-0000-00000000000a/resourcegroups/shop-rg/providers/microsoft.containerservice/managedclusters/shop-aks"

func testRequestContext() *security.RequestContext {
	return security.NewRequestContext(context.Background(), security.NewSecurityContextForAuditRelay("tenant-1", ""), slog.Default(), nil, nil)
}

func withAKSLookup(t *testing.T, fn func(cloudAccountID, nodeResourceGroup string) (*aksClusterRow, error)) {
	t.Helper()
	prev := findAKSClusterByNodeResourceGroup
	findAKSClusterByNodeResourceGroup = fn
	t.Cleanup(func() { findAKSClusterByNodeResourceGroup = prev })
}

func TestResolveAKSClusterIdentity(t *testing.T) {
	var gotAccount, gotRG string
	withAKSLookup(t, func(account, rg string) (*aksClusterRow, error) {
		gotAccount, gotRG = account, rg
		return &aksClusterRow{ResourceID: testAKSResourceID, Name: "shop-aks"}, nil
	})
	attrs := map[string]string{
		"k8s_provider":                "AKS",
		"cloud_account_id":            "acct-1",
		"k8s_provider_resource_group": "mc_shop-rg_shop-aks_eastus",
	}
	resolveAKSClusterIdentity(testRequestContext(), attrs)

	if gotAccount != "acct-1" || gotRG != "mc_shop-rg_shop-aks_eastus" {
		t.Errorf("looked up (%q, %q), want the linked account and the reported node resource group", gotAccount, gotRG)
	}
	if attrs["k8s_provider_resource_group"] != "shop-rg" {
		t.Errorf("resource group = %q, want the cluster's own shop-rg", attrs["k8s_provider_resource_group"])
	}
	if attrs["k8s_provider_cluster_name"] != "shop-aks" {
		t.Errorf("cluster name = %q, want shop-aks", attrs["k8s_provider_cluster_name"])
	}
	if got := aksSubscription(attrs); got != "00000000-0000-0000-0000-00000000000a" {
		t.Errorf("subscription = %q, want the one in the cluster's resource id", got)
	}
}

func TestResolveAKSClusterIdentityProviderCase(t *testing.T) {
	withAKSLookup(t, func(string, string) (*aksClusterRow, error) {
		return &aksClusterRow{ResourceID: testAKSResourceID, Name: "shop-aks"}, nil
	})
	attrs := map[string]string{"k8s_provider": "aks", "cloud_account_id": "a", "k8s_provider_resource_group": "mc_x"}
	resolveAKSClusterIdentity(testRequestContext(), attrs)
	if attrs["k8s_provider_resource_group"] != "shop-rg" {
		t.Errorf("a lower-case provider must still resolve; resource group = %q", attrs["k8s_provider_resource_group"])
	}
}

func TestAKSSubscriptionFallsBackToReported(t *testing.T) {
	attrs := map[string]string{"k8s_provider_account_number": "00000000-0000-0000-0000-00000000000b"}
	if got := aksSubscription(attrs); got != "00000000-0000-0000-0000-00000000000b" {
		t.Errorf("subscription = %q, want the reported one when inventory gave none", got)
	}
}

func TestResolveAKSClusterIdentityLeavesAttributesWhenUnresolved(t *testing.T) {
	cases := map[string]struct {
		attrs  map[string]string
		lookup func(string, string) (*aksClusterRow, error)
	}{
		"not AKS": {
			attrs:  map[string]string{"k8s_provider": "EKS", "cloud_account_id": "a", "k8s_provider_resource_group": "rg"},
			lookup: func(string, string) (*aksClusterRow, error) { t.Error("EKS must not be looked up"); return nil, nil },
		},
		"no linked account": {
			attrs:  map[string]string{"k8s_provider": "AKS", "k8s_provider_resource_group": "rg"},
			lookup: func(string, string) (*aksClusterRow, error) { t.Error("no account, no lookup"); return nil, nil },
		},
		"not in inventory": {
			attrs:  map[string]string{"k8s_provider": "AKS", "cloud_account_id": "a", "k8s_provider_resource_group": "rg"},
			lookup: func(string, string) (*aksClusterRow, error) { return nil, nil },
		},
		"lookup fails": {
			attrs:  map[string]string{"k8s_provider": "AKS", "cloud_account_id": "a", "k8s_provider_resource_group": "rg"},
			lookup: func(string, string) (*aksClusterRow, error) { return nil, errors.New("db down") },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			withAKSLookup(t, tc.lookup)
			before := map[string]string{}
			for k, v := range tc.attrs {
				before[k] = v
			}
			resolveAKSClusterIdentity(testRequestContext(), tc.attrs)
			if len(tc.attrs) != len(before) {
				t.Errorf("attributes changed: %v -> %v", before, tc.attrs)
			}
			for k, v := range before {
				if tc.attrs[k] != v {
					t.Errorf("%s changed: %q -> %q", k, v, tc.attrs[k])
				}
			}
		})
	}
}

func TestResolveAKSClusterIdentityKeepsAReportedName(t *testing.T) {
	withAKSLookup(t, func(string, string) (*aksClusterRow, error) {
		return &aksClusterRow{ResourceID: testAKSResourceID, Name: "shop-aks"}, nil
	})
	attrs := map[string]string{"k8s_provider": "AKS", "cloud_account_id": "a", "k8s_provider_resource_group": "mc_x", "k8s_provider_cluster_name": "reported"}
	resolveAKSClusterIdentity(testRequestContext(), attrs)
	if attrs["k8s_provider_cluster_name"] != "reported" {
		t.Errorf("a cluster name the agent reported must win; got %q", attrs["k8s_provider_cluster_name"])
	}
}

func TestAzureResourceGroupFromID(t *testing.T) {
	cases := map[string]string{
		testAKSResourceID: "shop-rg",
		"/subscriptions/x/resourceGroups/Mixed_Case.RG/providers/y/z": "Mixed_Case.RG",
		"":                 "",
		"/subscriptions/x": "",
	}
	for in, want := range cases {
		if got := azureResourceGroupFromID(in); got != want {
			t.Errorf("azureResourceGroupFromID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAKSNodePoolListCommand(t *testing.T) {
	cmd, err := aksNodePoolListCommand("00000000-0000-0000-0000-00000000000a", "shop-rg", "shop-aks")
	if err != nil {
		t.Fatal(err)
	}
	want := "az aks nodepool list --resource-group shop-rg --cluster-name shop-aks --output json --subscription 00000000-0000-0000-0000-00000000000a"
	if cmd != want {
		t.Errorf("command = %q\nwant      %q", cmd, want)
	}

	// No valid subscription: the flag is left off rather than guessed.
	if cmd, _ := aksNodePoolListCommand("", "shop-rg", "shop-aks"); cmd != "az aks nodepool list --resource-group shop-rg --cluster-name shop-aks --output json" {
		t.Errorf("command without subscription = %q", cmd)
	}

	// Azure allows letters of any script in resource group names.
	if _, err := aksNodePoolListCommand("", "prod-café", "shop-aks"); err != nil {
		t.Errorf("a Unicode resource group must be accepted: %v", err)
	}

	for _, bad := range [][2]string{{"rg $(id)", "shop-aks"}, {"rg`id`", "shop-aks"}, {"rg;rm -rf /", "shop-aks"}, {"shop-rg", "aks --query x"}, {"", "shop-aks"}, {"shop-rg", ""}} {
		if _, err := aksNodePoolListCommand("", bad[0], bad[1]); err == nil {
			t.Errorf("expected rejection of resource group %q / cluster %q", bad[0], bad[1])
		}
	}
}
