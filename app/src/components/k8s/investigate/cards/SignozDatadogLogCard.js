import { LogsIcon } from '@assets';
import SignozDatadogLogs from '@components/k8s/details/SignozDatadogLogs';
import ExecutedQueryInfo from '@shared/ExecutedQueryInfo';
import LogGroupsView from './LogGroupsView';
import { base64Converter, unzipData } from './util';
import { safeJSONParse } from 'src/utils/common';

let logCardIdx = 0;

class SignozDatadogLogCard {
  // The id is the event plus the evidence's position on it. The page builds its card list
  // more than once and keeps the first card for each id, so the id has to be the same on
  // every build; a running counter gave the same evidence a new id each time, and the card
  // was shown twice.
  constructor(data, event, evidenceIndex) {
    this.id =
      evidenceIndex === undefined || evidenceIndex === null
        ? `SignozDatadogLogCard_${logCardIdx++}`
        : `SignozDatadogLogCard_${event?.id ?? ''}_${evidenceIndex}`;
    this.icon = LogsIcon;
    this.text = data?.additional_info?.title || 'Review Log';
    this.resolveButton = false;
    this.logs = data;
    this.insightData = [];
    this.renderContent = false;
    this.logsData = [];
  }

  canRenderContent = async () => {
    this.renderContent = false;
    const isGz = (this.logs?.type === 'gz' && this.logs?.filename?.endsWith('log.gz')) || this.logs?.filename?.endsWith('.gz');
    if (isGz) {
      let gzObject = this.logs.data;
      const gzData = base64Converter(gzObject);
      try {
        let unzippedData = await unzipData(gzData);
        const combinedData = unzippedData.replace(/\n$/, '');
        const parsedLogData = safeJSONParse(combinedData);
        const mappedData = parsedLogData.map((item) => ({
          timestamp: item.attributes.timestamp || '',
          severity: item.attributes.status || '',
          message: item.attributes.message || '',
          labels: { ...item.attributes },
        }));
        this.logsData = mappedData;
        this.renderContent = true;
      } catch {
        console.error('Error processing log data');
      }
    } else {
      const rawData = this.logs?.text || this.logs?.data || '{}';
      const text = rawData;
      try {
        let parsedText = typeof rawData === 'string' ? safeJSONParse(text) : rawData;
        if (parsedText && this.logs.additional_info?.action_name?.includes('logs')) {
          parsedText = parsedText.data;
        }
        const isNewFormat =
          Array.isArray(parsedText) &&
          parsedText.length > 0 &&
          typeof parsedText[0].timestamp === 'string' &&
          typeof parsedText[0].message === 'string';

        if (!isNewFormat) {
          if (parsedText && Object.keys(parsedText).length > 0) {
            const list = parsedText?.data?.result || [];
            if (list.length > 0) {
              const transformed =
                list?.[0]?.list?.map((item) => {
                  const { timestamp, data } = item;
                  const {
                    body,
                    severity_text,
                    attributes_string = {},
                    attributes_bool = {},
                    attributes_float64 = {},
                    attributes_int64 = {},
                    resources_string = {},
                    ...rest
                  } = data;

                  const labels = {
                    ...attributes_string,
                    ...attributes_bool,
                    ...attributes_float64,
                    ...attributes_int64,
                    ...resources_string,
                    ...rest,
                  };

                  return {
                    timestamp,
                    message: body || '',
                    labels,
                    severity: severity_text || '',
                  };
                }) || [];
              this.logsData = transformed;
            }
          }
        } else {
          this.logsData = parsedText.map((item) => ({
            timestamp: item.timestamp || '',
            message: item.message || '',
            labels: item.labels || {},
            severity: item.severity || '',
          }));
        }
        this.insightData = this.logs?.insight || [];
        this.renderContent = true;
      } catch (e) {
        console.error('Failed to parse log data in SignozDatadogLogCard:', e);
        this.renderContent = false;
      }
    }
    return this.renderContent;
  };

  getHighLightsData = () => {
    return this.insightData;
  };

  getContentComponents = () => {
    return [() => this.renderSignozLogs()];
  };

  renderSignozLogs = () => {
    return (
      <>
        <ExecutedQueryInfo query={this.logs?.additional_info?.executed_query} provider={this.logs?.additional_info?.provider} />
        <LogGroupsView
          additionalInfo={this.logs?.additional_info}
          rawView={<SignozDatadogLogs logData={this.logsData} />}
          idPrefix={`${this.id}-log-groups`}
        />
      </>
    );
  };
}

export default SignozDatadogLogCard;
