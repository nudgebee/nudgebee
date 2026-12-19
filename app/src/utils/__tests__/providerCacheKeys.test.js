import cache from '@lib/cache';
import { invalidateProviderCache, logsProviderCacheKey, metricsProviderCacheKey } from '../providerCacheKeys';

/*
 * #43218: the Integrations modal evicted `${id}-log` / `${id}-metrics` while the Logs
 * and Metrics pages cached under `-log-v5` / `-metrics-v4`, so turning a cluster's
 * provider off left the old one cached for up to an hour. Writer and invalidator now
 * share these helpers; this pins that they agree.
 */
describe('providerCacheKeys', () => {
  beforeEach(() => cache.clear());

  it('evicts the logs provider the Logs page cached', () => {
    cache.set(logsProviderCacheKey('acc-1'), { provider: 'otel_clickhouse' }, 3600);
    invalidateProviderCache('acc-1', 'default_log_provider');
    expect(cache.get(logsProviderCacheKey('acc-1'))).toBeNull();
  });

  it('evicts the metrics provider the Metrics page cached', () => {
    cache.set(metricsProviderCacheKey('acc-1'), { provider: 'prometheus' }, 3600);
    invalidateProviderCache('acc-1', 'default_metrics_provider');
    expect(cache.get(metricsProviderCacheKey('acc-1'))).toBeNull();
  });

  it('only evicts the account it was asked about', () => {
    cache.set(logsProviderCacheKey('acc-1'), { provider: 'loki' }, 3600);
    cache.set(logsProviderCacheKey('acc-2'), { provider: 'loki' }, 3600);
    invalidateProviderCache('acc-1', 'default_log_provider');
    expect(cache.get(logsProviderCacheKey('acc-2'))).toEqual({ provider: 'loki' });
  });

  it.each(['default_traces_provider', 'something_else', undefined])('leaves the cache alone for %s', (flag) => {
    cache.set(logsProviderCacheKey('acc-1'), { provider: 'loki' }, 3600);
    cache.set(metricsProviderCacheKey('acc-1'), { provider: 'prometheus' }, 3600);
    invalidateProviderCache('acc-1', flag);
    expect(cache.get(logsProviderCacheKey('acc-1'))).toEqual({ provider: 'loki' });
    expect(cache.get(metricsProviderCacheKey('acc-1'))).toEqual({ provider: 'prometheus' });
  });
});
