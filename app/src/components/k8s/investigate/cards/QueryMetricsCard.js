import { MetricsInvestigateIcon } from '@assets';
import QueryMetrics from '@components/k8s/details/QueryMetrics';
import { formatDateForPlusMinusDuration, safeJSONParse } from 'src/utils/common';
import { formatMetricValue } from '@lib/promqlUnit';
import { summarizeQueryMetrics } from './cardSummaries';
import { withUtcTimezone } from './timestamp';

let queryMetricsCardIdx = 0;

// This evidence does not record which query language produced it (PromQL, NRQL,
// Datadog, Elasticsearch), so no unit is read from its query; the numbers are
// only made readable: 0.0004 stays 0.0004 rather than 0.00.
const formatUnitless = (value) => formatMetricValue(value, null);

// The highlights the action wrote with the evidence ("Memory used: 13.4% at 19:06 UTC,
// peak 95.9% at 19:23 UTC"), when it wrote any. They are stored as an array or as its
// JSON text.
const authoredInsights = (insight) => {
  const list = typeof insight === 'string' ? safeJSONParse(insight) : insight;
  return Array.isArray(list) ? list.filter((item) => item?.message) : [];
};

class QueryMetricsCard {
  // The id is the event plus the evidence's position on it. The page builds its card list
  // more than once and keeps the first card for each id, so the id has to be the same on
  // every build; a running counter gave the same evidence a new id each time, and the card
  // was shown twice. The event id keeps two events' cards apart.
  constructor(query, evidenceData, event, evidenceIndex) {
    this.id =
      evidenceIndex === undefined || evidenceIndex === null
        ? `QueryMetricsCard_${queryMetricsCardIdx++}`
        : `QueryMetricsCard_${event?.id ?? ''}_${evidenceIndex}`;
    this.text = evidenceData?.additional_info?.title || `Metrics Explorer`;
    this.icon = MetricsInvestigateIcon;
    this.resolveButton = false;
    this.insightData = [];
    this.renderContent = false;
    this.query = query;
    this.event = event;
    this.evidenceData = evidenceData;
    this.preparedEvidences = [];
  }

  canRenderContent = async () => {
    this.renderContent = false;
    if (this.query && Array.isArray(this.query) && this.query.length) {
      this.renderContent = true;
    } else if (this.evidenceData) {
      const parsedJson = safeJSONParse(this.evidenceData?.data);
      if (parsedJson) {
        const hasData = (parsedJson?.data || parsedJson).results?.some((result) =>
          result.payload?.some((item) => item.values?.some((v) => v !== null && v !== undefined))
        );
        if (hasData) {
          this.preparedEvidences = (parsedJson?.data || parsedJson).results;
          const authored = authoredInsights(this.evidenceData?.insight);
          this.insightData = authored.length ? authored : summarizeQueryMetrics(this.preparedEvidences);
          this.renderContent = true;
        }
      }
    }
    return this.renderContent;
  };

  getHighLightsData = () => {
    return this.insightData;
  };

  getContentComponents = () => {
    return [() => this.renderMetricsQueryResult()];
  };

  renderMetricsQueryResult = () => {
    const startDate = withUtcTimezone(this.event.starts_at);
    const plusMinus30MinDuration = formatDateForPlusMinusDuration(new Date(startDate).getTime(), 30);
    return (
      <QueryMetrics
        formatValue={formatUnitless}
        showDrilldown={true}
        preparedEvidences={this.preparedEvidences}
        showExtraOptions={false}
        showQueryBox={false}
        chartView={true}
        showDateTime={false}
        accountId={this.event.cloud_account_id}
        queriesToExecute={this.query}
        dateTime={{
          startTime: plusMinus30MinDuration.dateMinusMinutes,
          endTime: plusMinus30MinDuration.datePlusMinutes,
        }}
      />
    );
  };
}

export default QueryMetricsCard;
