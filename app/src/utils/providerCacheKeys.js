import cache from '@lib/cache';

/**
 * Cache keys for an account's resolved default provider, as the Logs and Metrics pages
 * store it for an hour. Whatever writes one of these and whatever evicts it must both
 * go through the helpers below: the Integrations modal once evicted `${id}-log` while
 * the Logs page wrote `${id}-log-v5`, so turning a provider off left the old one cached
 * (#43218). Bump the version suffix here, and both sides move together.
 */
export const logsProviderCacheKey = (accountId) => `${accountId}-log-v5`;
export const metricsProviderCacheKey = (accountId) => `${accountId}-metrics-v4`;

const KEY_BY_PROVIDER_FLAG = {
  default_log_provider: logsProviderCacheKey,
  default_metrics_provider: metricsProviderCacheKey,
};

/**
 * Evicts the cached provider that one integration flag feeds. default_traces_provider
 * (and any other flag) is a no-op: nothing caches the traces provider.
 *
 * @param {string} accountId the cloud account whose mapping changed
 * @param {string} providerFlag the integration flag that changed, e.g. default_log_provider
 */
export const invalidateProviderCache = (accountId, providerFlag) => {
  const keyFor = KEY_BY_PROVIDER_FLAG[providerFlag];
  if (keyFor) {
    cache.del(keyFor(accountId));
  }
};
