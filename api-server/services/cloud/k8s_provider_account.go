package cloud

import "fmt"

// K8sProviderAccountMatchSQL returns a SQL condition that is true when the
// cloud_accounts row aliased by account is the cloud account a Kubernetes
// cluster reports in its k8s_provider_account_number attribute (the SQL
// expression value).
//
// EKS and GKE report what cloud_accounts.account_number holds for their cloud
// (the AWS account number, the GCP project id). AKS reports the subscription
// id, but an Azure account's account_number is its Entra tenant id and its
// subscriptions are the comma-separated list in assume_role, so for Azure the
// value is matched against that list; an empty value never matches, since a
// stray comma in assume_role leaves an empty element. Every place that links a
// cluster to its cloud account must use this, so the rule is written once.
//
// account and value are SQL identifiers / placeholders chosen by the caller,
// never user input.
func K8sProviderAccountMatchSQL(account, value string) string {
	return fmt.Sprintf(
		"(%[1]s.account_number = %[2]s OR (%[1]s.cloud_provider = 'Azure' AND %[2]s <> '' AND lower(%[2]s) = ANY(string_to_array(lower(replace(COALESCE(%[1]s.assume_role, ''), ' ', '')), ','))))",
		account, value)
}
