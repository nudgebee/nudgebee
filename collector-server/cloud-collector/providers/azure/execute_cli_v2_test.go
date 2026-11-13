package azure

import (
	"testing"

	"github.com/google/shlex"

	"nudgebee/collector/cloud/providers"

	"github.com/stretchr/testify/require"
)

func TestExecuteCliCommandV2RejectsCredentialAndWrongCliCommands(t *testing.T) {
	tests := []struct {
		command string
		want    string
	}{
		{command: "az login", want: "not allowed"},
		{command: "az --debug login", want: "not allowed"},
		{command: "az logout", want: "not allowed"},
		{command: "az account clear", want: "not allowed"},
		{command: "az account get-access-token", want: "cannot export"},
		{command: "az aks get-credentials --name cluster", want: "cannot export"},
		{command: "az storage blob download --container-name c --name n --file local", want: "cannot transfer"},
		{command: "az extension add --source https://example.com/x.whl", want: "cannot be installed"},
		{command: "az --only-show-errors extension update --name ssh", want: "cannot be installed"},
		{command: "az extension --only-show-errors add --source https://example.com/x.whl --yes", want: "cannot be installed"},
		{command: "az extension --debug update --name ssh", want: "cannot be installed"},
		{command: "az extension -n ssh add", want: "cannot be installed"},
		{command: "az --subscription s1 extension add --name ssh", want: "cannot be installed"},
		{command: "az upgrade --yes", want: "cannot be installed"},
		{command: "az --debug upgrade", want: "cannot be installed"},
		{command: "gcloud projects list", want: "must start with az"},
	}
	for _, tt := range tests {
		_, err := (&azureProvider{}).ExecuteCliCommandV2(nil, providers.Account{}, tt.command)
		require.ErrorContains(t, err, tt.want)
	}
}

func TestAzureCliInstallCommandAllowsReadsAndVmExtensions(t *testing.T) {
	for _, command := range []string{
		"az extension list",
		"az extension show --name ssh",
		"az extension list-available --output table",
		"az vm extension update --resource-group rg --vm-name vm --name ext",
		"az vm extension set --resource-group rg --vm-name vm --name ext --publisher p",
		"az group list --query [?name=='upgrade']",
	} {
		args, err := shlex.Split(command)
		require.NoError(t, err)
		require.False(t, azureCliInstallCommand(args), command)
	}
}
