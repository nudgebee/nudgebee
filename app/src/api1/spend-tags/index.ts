import { queryGraphQL } from '@lib/HttpService';
import { GraphQLReadError, throwOnGraphQLErrors } from '@lib/accessDenied';
import { monthFilter } from '@api1/spend-windows';

/**
 * Spend by tag, from the spend_tag_* tables. They read the same window as
 * `spend_windows_v2` (this month through each account's last final day, against
 * the same days of last month) over cloud accounts only, one row per account,
 * so a currency's rows add up to its cloud bill.
 */

/** One account's spend this month that carries a key. */
export interface TagKeyRow {
  accountId: string;
  currency: string;
  key: string;
  covered: number;
  /** Distinct values of the key across every account read. */
  valueCount: number;
  dataThrough: string | null;
  /** The clouds whose accounts carry the key. */
  providers: string[];
  /**
   * The bill the key is measured against in this row's currency: the accounts
   * read on those clouds, or under a tag filter their filtered spend. Every
   * row of a key and currency carries the same figures.
   */
  scopeSpend: number;
  scopeAccounts: number;
  scopeDataThrough: string | null;
}

export type TagValueKind = 'value' | 'other_values' | 'untagged' | 'untagged_other_services' | 'untagged_no_resource';

/**
 * One account's share of a split by one key: a value (one of the currency's
 * top 50), the rest of the values, or spend without the key for one of the
 * currency's top services, or the rest of them.
 */
export interface TagValueRow {
  accountId: string;
  currency: string;
  kind: TagValueKind;
  value: string | null;
  service: string | null;
  mtdSpend: number;
  lmSamePeriodSpend: number;
  resourceCount: number;
  dataThrough: string | null;
}

/** A resource whose bill this month lacks the key, or carries one value of it. */
export interface TagResourceRow {
  accountId: string;
  currency: string;
  service: string | null;
  resourceId: string;
  resourceName: string | null;
  mtdSpend: number;
}

// Rows are per account: a few hundred keys or values × accounts at most.
const ROW_LIMIT = 10000;

const TAG_KEYS_QUERY = `
query SpendTagKeys($where: SpendTagWhereRequest, $limit: Int) {
  spend_tag_keys_v2(where: $where, limit: $limit) {
    rows { account_id currency_type tag_key covered_spend value_count data_through providers scope_spend scope_accounts scope_data_through }
    has_more
  }
}`;

const TAG_VALUES_QUERY = `
query SpendTagValues($where: SpendTagWhereRequest, $limit: Int) {
  spend_tag_values_v2(where: $where, limit: $limit) {
    rows { account_id currency_type row_kind tag_value resource_service_name mtd_spend lm_same_period_spend resource_count data_through }
    has_more
  }
}`;

const TAG_RESOURCES_QUERY = `
query SpendTagResources($where: SpendTagWhereRequest, $limit: Int) {
  spend_tag_resources_v2(where: $where, limit: $limit) {
    rows { account_id currency_type resource_service_name resource_id resource_name mtd_spend }
    has_more
  }
}`;

const toNumber = (v: unknown): number => (typeof v === 'number' && Number.isFinite(v) ? v : 0);

const accountFilter = (accountIds: string[]) => (accountIds.length === 1 ? { _eq: accountIds[0] } : { _in: accountIds });

/** Narrows every figure to bill lines whose tag `key` has `value`. */
export interface TagFilter {
  key: string;
  value: string;
}

// Each pair is its own filter object, so the server can AND several of them (a
// view's filter and a drawer's value).
const tagFilterWhere = (filters: TagFilter[] = []) =>
  filters.length ? { _and: filters.map((f) => ({ tag_filter_key: { _eq: f.key }, tag_filter_value: { _eq: f.value } })) } : {};

// A cut list would leave the rows short of the bill, so it is an error, not a partial answer.
async function readRows(query: string, operation: string, table: string, where: Record<string, unknown>, what: string): Promise<any[]> {
  const response = await queryGraphQL(query, operation, { where, limit: ROW_LIMIT });
  throwOnGraphQLErrors(response, `Failed to load ${what}`);
  const result = response?.data?.data?.[table];
  const rows = result?.rows;
  if (!Array.isArray(rows) || result?.has_more || rows.length >= ROW_LIMIT) throw new GraphQLReadError(`Failed to load ${what}`, false);
  return rows;
}

const apiSpendTags = {
  async listTagKeys({
    accountIds,
    month,
    tagFilters,
  }: {
    accountIds: string[];
    month?: string | null;
    tagFilters?: TagFilter[];
  }): Promise<TagKeyRow[]> {
    if (!accountIds?.length) return [];
    const rows = await readRows(
      TAG_KEYS_QUERY,
      'SpendTagKeys',
      'spend_tag_keys_v2',
      { account_id: accountFilter(accountIds), ...monthFilter(month), ...tagFilterWhere(tagFilters) },
      'tag coverage'
    );
    return rows.map((r: any) => ({
      accountId: r.account_id || '',
      currency: r.currency_type || 'USD',
      key: r.tag_key || '',
      covered: toNumber(r.covered_spend),
      valueCount: toNumber(r.value_count),
      dataThrough: r.data_through || null,
      providers: r.providers ? String(r.providers).split(',') : [],
      scopeSpend: toNumber(r.scope_spend),
      scopeAccounts: toNumber(r.scope_accounts),
      scopeDataThrough: r.scope_data_through || null,
    }));
  },

  async listTagValues({
    accountIds,
    tagKey,
    month,
    tagFilters,
  }: {
    accountIds: string[];
    tagKey: string;
    month?: string | null;
    tagFilters?: TagFilter[];
  }): Promise<TagValueRow[]> {
    if (!accountIds?.length) return [];
    const rows = await readRows(
      TAG_VALUES_QUERY,
      'SpendTagValues',
      'spend_tag_values_v2',
      { account_id: accountFilter(accountIds), tag_key: { _eq: tagKey }, ...monthFilter(month), ...tagFilterWhere(tagFilters) },
      'the split'
    );
    return rows.map((r: any) => ({
      accountId: r.account_id || '',
      currency: r.currency_type || 'USD',
      kind: r.row_kind as TagValueKind,
      value: r.tag_value ?? null,
      service: r.resource_service_name ?? null,
      mtdSpend: toNumber(r.mtd_spend),
      lmSamePeriodSpend: toNumber(r.lm_same_period_spend),
      resourceCount: toNumber(r.resource_count),
      dataThrough: r.data_through || null,
    }));
  },

  /**
   * The top resources of one service whose bill lacks the key, or, with
   * `tagValue`, the top resources carrying key = value (in one service when
   * one is named).
   */
  async listTagResources({
    accountIds,
    tagKey,
    service,
    tagValue,
    month,
    tagFilters,
  }: {
    accountIds: string[];
    tagKey: string;
    service?: string | null;
    tagValue?: string | null;
    month?: string | null;
    tagFilters?: TagFilter[];
  }): Promise<TagResourceRow[]> {
    if (!accountIds?.length) return [];
    const rows = await readRows(
      TAG_RESOURCES_QUERY,
      'SpendTagResources',
      'spend_tag_resources_v2',
      {
        account_id: accountFilter(accountIds),
        tag_key: { _eq: tagKey },
        ...(service ? { resource_service_name: { _eq: service } } : {}),
        ...(tagValue ? { tag_value: { _eq: tagValue } } : {}),
        ...monthFilter(month),
        ...tagFilterWhere(tagFilters),
      },
      'resources'
    );
    return rows.map((r: any) => ({
      accountId: r.account_id || '',
      currency: r.currency_type || 'USD',
      service: r.resource_service_name ?? null,
      resourceId: r.resource_id || '',
      resourceName: r.resource_name ?? null,
      mtdSpend: toNumber(r.mtd_spend),
    }));
  },
};

export default apiSpendTags;
