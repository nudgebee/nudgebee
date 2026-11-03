/**
 * The shell command that installs the Kubernetes agent for an account, given the
 * token from `agents_create_token`. Shared by every place that hands out a fresh
 * token (the account row's "Re-new Token" and the pending-install reminder), so
 * the two can't drift apart.
 */
export const buildK8sInstallCommand = (accessKey: string, accessSecret: string): string =>
  `wget https://raw.githubusercontent.com/nudgebee/k8s-agent/main/installation.sh && bash installation.sh -a "${accessKey}:${accessSecret}"`;

/**
 * Swaps the token on an agent that is already installed, keeping every other setting.
 * Re-running the install script instead resets the release to chart defaults (it runs
 * `helm upgrade --install` without `--reuse-values`), which drops a self-hosted relay /
 * collector address and the minimal-install flags. Assumes the script's default release
 * name and namespace (`nudgebee-agent`).
 */
export const buildK8sTokenRenewCommand = (accessKey: string, accessSecret: string): string =>
  `helm repo add nudgebee-agent https://nudgebee.github.io/k8s-agent/ --force-update && helm upgrade nudgebee-agent nudgebee-agent/nudgebee-agent --namespace nudgebee-agent --reset-then-reuse-values --set runner.nudgebee.auth_secret_key="${accessKey}:${accessSecret}"`;
