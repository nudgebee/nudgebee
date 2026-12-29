import { queryGraphQL, gqlStringify } from '@lib/HttpService';
import { getGlobalStartDate, getGlobalEndDate } from '@lib/contexts';
import { getBudgetExpectedMonthlyExpense } from '@lib/budget';

export const GET_DISTINCT_RESOURCE_TYPE = `
query ListDistinctResourceType {
  cloud_resourses: resource_groupings_v2(column_transformations: {expr: "distinct", name: "resource_type"}) {
    rows {
      type: resource_type
    }
  }
}
`;

export const GET_DISTINCT_REGION = `
query ListDistinctRegion($account:String) {
  cloud_resourses: resource_groupings_v2(where:{account_id:{_eq:$account}}, column_transformations: {expr: "distinct", name: "resource_region"}) {
    rows {
      region: resource_region
    }
  }
}
`;

export const GET_DISTINCT_SERVICE = `
query ListDistinctService($account:String) {
  cloud_resourses: resource_groupings_v2(where:{account_id:{_eq:$account}}, column_transformations: {expr: "distinct", name: "resource_service_name"}) {
    rows {
      service_name: resource_service_name
    }
  }
}
`;

const RESOURCE_DETAILS = `query ListCloudResources {
  cloud_resourses: resource_details_v2(where: __WHERE__, limit: 1) {
    rows {
      account
      arn
      account_name
      cloud_provider
      account_synced_at
      account_type
      sync_status
      status
      region
      created_at
      updated_at
      first_seen
      last_seen
      resource_created_on
      tags
      meta
      type
      name
      spend_amount
      recommendation_count
      recommendation_estimated_savings
      critical_recommendation_count
    }
  }
}`;

const SERVICE_RECOMMENDATION_GROUPINGS = `
query ServiceRecommendationGroupings {
  service_recommendations: recommendation_groupings_v2(
    where: __WHERE__,
    group_by: ["resource_cloud_service"],
    columns: ["resource_cloud_service", "count", "sum_estimated_savings"]
  ) {
    rows {
      resource_cloud_service
      count
      sum_estimated_savings
    }
  }
}
`;

/** Per-service recommendation count and savings, keyed by cloud service name. */
export interface IServiceRecommendationTotals {
  count: number;
  savings: number;
}

const apiResources = {
  getResourceType: async function () {
    try {
      const response = await queryGraphQL(GET_DISTINCT_RESOURCE_TYPE, 'ListDistinctResourceType', {});
      return {
        data: (response.data.data.cloud_resourses?.rows || []).map((c: any) => c.type),
      };
    } catch (err) {
      console.log('Your Error is', err);
      return err;
    }
  },
  getResourceServices: async function (account_id: string) {
    try {
      if (account_id === 'demo') {
        return {
          data: [],
        };
      }
      const response = await queryGraphQL(GET_DISTINCT_SERVICE, 'ListDistinctService', {
        account: account_id,
      });
      return {
        data: (response.data.data.cloud_resourses?.rows || []).map((c: any) => c.service_name),
      };
    } catch (err) {
      console.log('Your Error is', err);
      return err;
    }
  },
  getResourceDetils: async function (id: string, query: any = {}) {
    try {
      query = query || {};
      const startDate = query['startDate'] || getGlobalStartDate();
      const endDate = query['endDate'] || getGlobalEndDate();

      const whereParams: any = {
        id: { _eq: id },
        spend_date: {
          _gte: startDate instanceof Date ? startDate.toISOString() : startDate,
          _lte: endDate instanceof Date ? endDate.toISOString() : endDate,
        },
      };

      const formattedQuery = RESOURCE_DETAILS.replace('__WHERE__', gqlStringify(whereParams));
      const response = await queryGraphQL(formattedQuery, 'ListCloudResources', {});
      const rows = response?.data?.data?.cloud_resourses?.rows || [];
      const resource = rows[0] || null;

      if (resource) {
        // Map flat fields to nested structure for backward compatibility
        resource.cloud_account = {
          id: resource.account,
          account_name: resource.account_name,
          cloud_provider: resource.cloud_provider,
          synced_at: resource.account_synced_at,
          account_type: resource.account_type,
          sync_status: resource.sync_status,
        };
        resource.resourse_created_on = resource.resource_created_on;
        resource.spends_aggregate = {
          aggregate: { sum: { amount: resource.spend_amount } },
        };
        resource.recommendations_aggregate = {
          aggregate: {
            count: resource.recommendation_count,
            sum: { estimated_savings: resource.recommendation_estimated_savings },
          },
        };
        resource.critical_recommendations_aggregate = {
          aggregate: { count: resource.critical_recommendation_count },
        };
        resource.spend_estimated = getBudgetExpectedMonthlyExpense(resource.spend_amount);
      }

      return {
        data: resource,
      };
    } catch (err) {
      console.log('Your Error is', err);
      return err;
    }
  },
  async getResourceGroupings(
    limit = 10,
    offset = 0,
    query: {
      account_id: string;
      resource_service_name?: string;
      resource_type?: string;
      resource_type_nin?: string[];
      resource_region?: string;
      spend_start_date?: Date;
      spend_end_date?: Date;
      resourceStatus?: string;
      recommendationStatus?: string;
      resource_tag_key?: string;
    },
    groupBy = ['resource_service_name', 'account_id', 'tenant_id'],
    cols: Array<string> = [
      'tenant_id',
      'account_id',
      'resource_service_name',
      'count_resource',
      'sum_spend_amount',
      'sum_recommendation_estimated_savings',
      'count_recommendation',
    ],
    orderBy = { name: '', order: '' }
  ) {
    try {
      if (query.account_id === 'demo') {
        return {
          data: {
            resource_groupings: [],
            resource_groupings_aggregate: {
              aggregate: {
                count: 0,
              },
            },
          },
        };
      }
      const filterParams: any = {};
      if (query?.account_id) {
        filterParams['account_id'] = { _eq: query.account_id };
      }

      const endDate = query.spend_end_date;
      const startDate = query.spend_start_date;

      if (startDate && endDate) {
        filterParams['spend_date'] = {
          _between: {
            _gte: startDate.toISOString(),
            _lte: endDate.toISOString(),
          },
        };
      }

      filterParams['resource_status'] = query.resourceStatus ? { _eq: query.resourceStatus } : { _in: ['Active', 'Inactive'] };

      query.recommendationStatus = query.recommendationStatus ?? 'Open';
      filterParams['recommendation_status'] = { _eq: query.recommendationStatus };

      if (query.resource_service_name) {
        filterParams['resource_service_name'] = { _eq: query.resource_service_name };
      }

      if (query.resource_type) {
        filterParams['resource_type'] = { _eq: query.resource_type };
      }

      // Support for excluding resource types (e.g., billing line items)
      if (query.resource_type_nin) {
        filterParams['resource_type'] = { _nin: query.resource_type_nin };
      }

      if (query.resource_region) {
        filterParams['resource_region'] = { _eq: query.resource_region };
      }

      if (query.resource_tag_key) {
        filterParams['resource_tags'] = { _has_key: query.resource_tag_key };
      }

      const LIST_RESOURCE_GROUPINGS = `
query k8s_resource_groupings($limit:Int,$offset:Int){
  resource_groupings: resource_groupings_v2(where:__WHERE__, group_by:__GROUP_BY__, limit:$limit,offset:$offset,order_by:__ORDER_BY__){
    rows{
      __COLS__
    }
  }

  resource_groupings_aggregate: resource_groupings_v2(where:__WHERE__, group_by:__GROUP_BY__, columns:__FIRST_COL__){
    rows{
      __FIRST_COL__
    }
  }
}
`;
      let formattedQuery = LIST_RESOURCE_GROUPINGS.replaceAll('__WHERE__', gqlStringify(filterParams));
      formattedQuery = formattedQuery.replaceAll('__GROUP_BY__', gqlStringify(groupBy));
      formattedQuery = formattedQuery.replaceAll('__COLS__', cols.join(' '));
      formattedQuery = formattedQuery.replaceAll('__FIRST_COL__', cols[0]);
      if (orderBy.name) {
        const orderWithNulls = orderBy.order === 'desc' ? 'desc_nulls_last' : 'asc_nulls_last';
        formattedQuery = formattedQuery.replaceAll('__ORDER_BY__', gqlStringify([{ column: orderBy.name, order: orderWithNulls }], ['order']));
      } else {
        formattedQuery = formattedQuery.replaceAll('__ORDER_BY__', `[]`);
      }

      const response = await queryGraphQL(formattedQuery, 'k8s_resource_groupings', {
        limit: limit,
        offset: offset,
      });

      // Count the number of groups (rows) returned by the aggregate query
      const aggregateCount = response?.data?.data?.resource_groupings_aggregate?.rows?.length ?? 0;

      return {
        data: {
          resource_groupings: response?.data?.data?.resource_groupings?.rows,
          resource_groupings_aggregate: {
            aggregate: {
              count: aggregateCount,
            },
          },
        },
      };
    } catch (error) {
      console.log('Your Error is', error);
      return error;
    }
  },
  // Per-service recommendation totals for the Services tab.
  //
  // Deliberately NOT resource_groupings_v2, even though it already carries
  // count_recommendation / sum_recommendation_estimated_savings: that view's service
  // rollup re-approximates this one and diverges from it four ways (#39707) —
  // it INNER JOINs a live cloud_resourses row (metadata.go, recJoin `join resource_base`),
  // the caller above defaults recommendation_status to 'Open' alone, it sums every
  // fan-out row rather than the primary one, and it lets negative savings subtract.
  // recommendation_groupings_v2 is what each service's Summary and the Optimize tabs
  // read, so reading it here is what makes the three screens agree.
  //
  // No spend-date filter, by design: recommendations are not period-scoped, and the
  // Summary this has to match does not scope them either.
  async getServiceRecommendationGroupings(accountId: string, region?: string | null) {
    const totals: Record<string, IServiceRecommendationTotals> = {};
    if (!accountId || accountId === 'demo') return totals;

    const where: any = { account_id: { _eq: accountId }, status: { _in: ['Open', 'Assigned'] } };
    if (region) {
      where.resource_region = { _eq: region };
    }

    const query = SERVICE_RECOMMENDATION_GROUPINGS.replace('__WHERE__', gqlStringify(where));
    const response = await queryGraphQL(query, 'ServiceRecommendationGroupings', {});
    const rows: { resource_cloud_service?: string; count?: number; sum_estimated_savings?: number }[] =
      response?.data?.data?.service_recommendations?.rows || [];

    rows.forEach((row) => {
      if (!row.resource_cloud_service) return;
      totals[row.resource_cloud_service] = {
        count: row.count ?? 0,
        savings: row.sum_estimated_savings ?? 0,
      };
    });
    return totals;
  },
  // Get filtered resource counts - excludes billing line items using resource_groupings_v2
  async getFilteredResourceCounts(accountId: string) {
    if (accountId === 'demo') return { data: [] };
    try {
      // Build filter params safely using gqlStringify
      const filterParams = buildFilteredResourceCountsWhere(accountId);

      // Use resource_groupings_v2 with _not_in filter to properly aggregate resource counts
      const FILTERED_RESOURCES_QUERY = `
query FilteredResourceCounts {
  resource_groupings: resource_groupings_v2(
    where: __WHERE__,
    group_by: ["resource_service_name"],
    columns: ["resource_service_name", "count_resource"]
  ) {
    rows {
      resource_service_name
      count_resource
    }
  }
}
`;

      const formattedQuery = FILTERED_RESOURCES_QUERY.replace('__WHERE__', gqlStringify(filterParams));
      const response = await queryGraphQL(formattedQuery, 'FilteredResourceCounts', {});

      // Map the response to expected format
      const rows = response?.data?.data?.resource_groupings?.rows || [];
      const services = rows
        .map((r: { resource_service_name: string; count_resource: number }) => ({
          service_name: r.resource_service_name,
          count: r.count_resource || 0,
        }))
        .filter((s: { service_name: string; count: number }) => s.service_name)
        .sort(
          (a: { service_name: string; count: number }, b: { service_name: string; count: number }) =>
            servicePriorityRank(a.service_name) - servicePriorityRank(b.service_name) || b.count - a.count
        );

      return { data: services };
    } catch (error) {
      console.log('Error fetching filtered resource counts:', error);
      throw error;
    }
  },
};

const SERVICE_PRIORITY_ORDER = [
  // AWS — compute, storage, database, then networking/CDN
  'AmazonEC2',
  'AmazonS3',
  'AmazonRDS',
  'AWSLambda',
  'AmazonEKS',
  'AmazonECS',
  'AmazonDynamoDB',
  'AmazonElastiCache',
  'AmazonCloudFront',
  'AmazonVPC',
  // GCP
  'Compute Engine',
  'Cloud Storage',
  'Cloud SQL',
  'Kubernetes Engine',
  'Cloud Run',
  'Cloud Functions',
  'BigQuery',
  'Networking',
  // Azure
  'microsoft.compute/virtualmachines',
  'microsoft.storage/storageaccounts',
  'microsoft.sql/servers',
  'microsoft.containerservice/managedclusters',
  'microsoft.web/sites',
  'microsoft.documentdb/databaseaccounts',
  'microsoft.cache/redis',
  'microsoft.network/virtualnetworks',
];

const SERVICE_PRIORITY_RANK = new Map(SERVICE_PRIORITY_ORDER.map((name, i) => [name, i] as const));
const servicePriorityRank = (name: string) => SERVICE_PRIORITY_RANK.get(name) ?? Number.MAX_SAFE_INTEGER;

// Billing line item types to exclude (not actual resources)
const EXCLUDED_RESOURCE_TYPES = [
  // AWS billing line items
  'data-transfer',
  'api-request',
  'usage',
  'cpu-credits',
  'data-payload',
  'storage-snapshot',
  // ARN-derived snapshot rows (EBS/RDS snapshots), and the EBS/RDS IOPS and
  // throughput charges: one account had 546k `snapshot` rows under AmazonEC2.
  'snapshot',
  'provisioned-throughput',
  'system-operation',
  'request',
  'requests',
  'data',
  'bandwidth',
  'tax',
  // GCP billing aggregates (actual resources have googleapis.com in type)
  'compute-engine',
  'cloud-sql',
  'kubernetes-engine',
  'networking',
  'bigquery',
  'vertex-ai',
  'vertex-ai-model',
  'subnet',
];

// Services whose Resource Summary tile names one resource kind ("EC2 Instances",
// "S3 Buckets"): count only that kind's types, the same ones the service's
// drill-down tab lists (ec2/Instances.tsx ec2TypeMap, s3/Instances.tsx s3TypeMap).
// A service_name spans many types (AmazonEC2 = instances, volumes, snapshots,
// billing line items), so a deny-list alone lets every new type inflate the tile.
export const SERVICE_PRIMARY_RESOURCE_TYPES: Record<string, string[]> = {
  AmazonEC2: ['compute-instance'],
  'Compute Engine': ['compute.googleapis.com/Instance'],
  'microsoft.compute/virtualmachines': ['virtualmachines'],
  AmazonS3: ['storage'],
  'Cloud Storage': ['storage.googleapis.com/Bucket'],
  'microsoft.storage/storageaccounts': ['storageaccounts'],
};

export function buildFilteredResourceCountsWhere(accountId: string) {
  const mappedServices = Object.keys(SERVICE_PRIMARY_RESOURCE_TYPES);
  return {
    account_id: { _eq: accountId },
    resource_status: { _in: ['Active', 'Inactive'] },
    _or: [
      ...mappedServices.map((service) => ({
        resource_service_name: { _eq: service },
        resource_type: { _in: SERVICE_PRIMARY_RESOURCE_TYPES[service] },
      })),
      {
        resource_service_name: { _not_in: mappedServices },
        resource_type: { _not_in: EXCLUDED_RESOURCE_TYPES },
      },
    ],
  };
}

export default apiResources;
