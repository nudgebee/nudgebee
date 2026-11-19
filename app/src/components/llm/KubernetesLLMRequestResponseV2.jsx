import apiAskNudgebee from '@api1/ask-nudgebee';
import { decisionsRecord } from '@api1/memory';
import { isOSSDeploymentMode } from '@hooks/useBCortexEnabled';
import { ShareIconBlue } from '@assets';
import Chart from '@ui/Chart';
import Text from '@shared/format/Text';
import CopyButton from '@shared/buttons/CopyButton';
import Tooltip from '@ui/Tooltip';
import { Divider } from '@ui/Divider';
import { Link } from '@ui/Link';
import MarkDowns from '@shared/viewers/MarkDowns';
import CustomTable from '@shared/tables/CustomTable';
import FeedbackComponent from '@ui/FeedbackVote';
import { SummaryBlock } from '@components/k8s/KubernetesClusterSummary';
import Duration from '@components/llm/common/Duration';
import LLMAnswerRenderer from './common/LLMAnswerRenderer';
import KubernetesSecurityDetails from '@components/recommendations/security/KubernetesSecurityDetails';
import { Box, Grid, Typography } from '@mui/material';
import SafeIcon from '@shared/icons/SafeIcon';
import PropTypes from 'prop-types';
import React, { useEffect, useMemo, useState } from 'react';
import { ds } from '@utils/colors';
import { unwrapTypedValueString } from '@utils/common';
import { convertToReadableFormat } from 'src/utils/common';
import KubernetesTable from '@components/k8s/common/KubernetesTable';
import { mapToTableData } from '@components/k8s/common/logTableMapper';
import { LogDate } from '@components/k8s/common/LogDate';
import { AgentTokenUsage } from './common/TokenUsageDisplay';
import { Button } from '@ui/Button';
import ReferencesPopover from './common/ReferencesModal';
import { uniqueReferences } from '@components/llm/utils/stepReferences';
import SavedMemoryLine from './common/SavedMemoryLine';
import FileDownloadIcon from '@mui/icons-material/FileDownload';
import CheckIcon from '@mui/icons-material/Check';
import { toast } from '@ui/Toast';
import { useRouter } from 'next/router';
import DashboardOutlinedIcon from '@mui/icons-material/DashboardOutlined';
import { useOptionalNubiGlobalChat } from '@context/NubiGlobalChatContext';
import {
  DASHBOARD_BUILDER_SOURCE,
  NUBI_DRAFT_PARAM,
  extractGeneratedDashboard,
  stashGeneratedDashboard,
} from '@components/k8s/dashboards/generatedDashboard';

const KubernetesLLMRequestResponse = (props) => {
  const [sentFeedback, setSentFeedback] = useState({});
  const [recordsPerPage, setRecordsPerPage] = useState(5);
  const [currentPage, setCurrentPage] = useState(0);
  const [referencesAnchorEl, setReferencesAnchorEl] = useState(null);
  const router = useRouter();
  const nubiChat = useOptionalNubiGlobalChat();

  // A dashboard generation (Dashboards page → Generate with Nubi) answers with a
  // dashboard definition; this reopens it on the Dashboards page as an unsaved draft.
  // Each answer opens its own turn: after a follow-up the latest turn may not be
  // a dashboard, and the one shown above this button still is.
  const conversationRow = props.conversationJson?.data?.llm_conversations?.[0];
  // The source marks the whole conversation, not this turn: a follow-up asked in
  // it is answered as plain chat. So the button is offered only where this turn's
  // own answer reads as a dashboard (which also requires the turn to have completed).
  const canOpenAsDashboard = useMemo(
    () =>
      conversationRow?.source === DASHBOARD_BUILDER_SOURCE &&
      Boolean(props.toolCall?.id) &&
      'model' in extractGeneratedDashboard(conversationRow, props.toolCall.id),
    [conversationRow, props.toolCall?.id]
  );
  const handleOpenAsDashboard = () => {
    const error = stashGeneratedDashboard(conversationRow, props.toolCall?.id);
    if (error) {
      toast.error(error);
      return;
    }
    nubiChat?.close();
    router.push(`/dashboards?${NUBI_DRAFT_PARAM}=nubi#list`);
  };

  useEffect(() => {
    // MessageStream batch-fetches feedback for every response in the conversation via
    // useMessageAdditionalData and passes the result down as `feedback` — skip the per-card
    // network call entirely in that case (feedbackManagedExternally is only ever passed
    // from that path). Other callers (LLMConversationWithTabs, investigate.jsx) don't pass
    // it and keep fetching their own single session's feedback as before.
    if (props.feedbackManagedExternally) {
      setSentFeedback(props.feedback ?? {});
      return;
    }
    if (props.toolCall.type == 'response') {
      apiAskNudgebee
        .getOwnFeedbackForSessionId({
          cloud_account_id: props.accountId,
          session_id: props.toolCall.id,
        })
        .then((res) => {
          const response = res?.data?.data?.ai_list_own_conversation_feedback?.rows ?? [];
          if (response.length == 1) {
            setSentFeedback({
              submitted: true,
              isPositive: response[0].useful === true,
              message: response[0].additional_notes ?? '',
            });
          } else {
            // No feedback for this response — clear any stale highlight a reused
            // component instance may still be holding (issue #32906).
            setSentFeedback({});
          }
        });
    }
  }, [props.toolCall.id, props.feedbackManagedExternally, props.feedback]);

  const onPageChange = (page, limit) => {
    setCurrentPage(page - 1);
    setRecordsPerPage(limit);
  };

  // Download the full conversation JSON. props.conversationJson is the raw
  // createConversationFetcher() response body the parent already fetched, threaded
  // down here. Critiques are fetched only here: nothing on screen shows them, and on a
  // long alert conversation they run to megabytes.
  const handleDownloadConversation = async () => {
    if (!props.conversationJson) {
      toast.error('No conversation data to download');
      return;
    }
    const downloadId = props.sessionId || props.conversationId || props.toolCall?.id || 'conversation';
    const critiques = conversationRow?.id
      ? await apiAskNudgebee.listConversationCritiques({ accountId: conversationRow.account_id, conversationId: conversationRow.id })
      : null;
    // listConversationCritiques never throws; it logs and returns its errors.
    if (critiques?.errors?.length) toast.error('Could not load critiques; the file is downloaded without them.');
    const json = { ...props.conversationJson, data: { ...props.conversationJson.data, critiques: critiques?.data ?? [] } };
    // The first load returns only the newest runs; say so in the file rather than let it pass as complete.
    const body = json.data.older_runs_omitted
      ? { note: 'Only the newest runs of this conversation are included; older runs were not loaded.', ...json }
      : json;
    const blob = new Blob([JSON.stringify(body, null, 2)], { type: 'application/json' });
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    link.download = `conversation-${downloadId}.json`;
    document.body.appendChild(link);
    link.click();
    document.body.removeChild(link);
    URL.revokeObjectURL(url);
  };

  let toolName = props.toolCall.tool;
  toolName = toolName?.replaceAll('_query', '');
  toolName = toolName?.replaceAll('query', '');
  toolName = toolName?.replaceAll('Query', '');
  toolName = toolName?.replaceAll('_command_executer', '');
  toolName = toolName?.replaceAll('_execute', '');
  toolName = toolName?.replaceAll('execute', '');
  toolName = toolName?.replaceAll('_Execute', '');
  toolName = toolName?.replaceAll('Execute', '');
  toolName = toolName?.replaceAll('_sql', '');
  toolName = toolName?.replaceAll('sql', '');
  toolName = toolName?.replaceAll('Sql', '');
  toolName = toolName?.replaceAll('_executor', '');
  toolName = toolName?.replaceAll('executor', '');
  toolName = toolName?.replaceAll('Executor', '');
  if (toolName == 'getResourceTraces' || toolName == 'traces_execute' || toolName == 'traces') {
    toolName = 'Traces';
  }
  if (toolName == 'GetSecurityIssues' || toolName == 'security' || toolName == 'security_execute') {
    toolName = 'Security';
  }
  if (toolName == 'docs' || toolName == 'search_docs' || toolName == 'docs_agent') {
    toolName = 'Docs';
  }

  const getTableData = (arrayData, checkAll) => {
    if (arrayData && arrayData.length > 0) {
      const headers = Object.keys(arrayData[0]);
      if (checkAll) {
        for (let i = 1; i < arrayData.length; i++) {
          let objectKeys = Object.keys(arrayData[i]);
          for (let j = 0; j < objectKeys.length; j++) {
            if (!headers.includes(objectKeys[j])) {
              headers.push(objectKeys[j]);
            }
          }
        }
      }

      let convertedJson = arrayData.map((row) => {
        const rowData = {};
        headers.forEach((header) => {
          rowData[header] = row[header];
        });
        return rowData;
      });
      const convertedJson2 = convertedJson.map((item) => {
        const components = Object.entries(item).map(([_key, value]) => {
          let value1 = value;
          if (typeof value === 'object' || Array.isArray(value)) {
            value1 = JSON.stringify(value);
          }
          return {
            component: <Text value={value1} showAutoEllipsis sx={{ minWidth: ds.space.mul(0, 25) }} />,
          };
        });
        if (item.tool === 'plan_update') {
          components.sx = { backgroundColor: 'var(--ds-background-200)' };
        }
        return components;
      });
      return { headers: headers.map((f) => convertToReadableFormat(f.replaceAll('_', ' '))), tableData: convertedJson2 };
    }
  };

  const getTableData1 = (objData) => {
    if (objData && Object.keys(objData).length > 0) {
      const keys = Object.keys(objData);
      const tableData = [
        keys.map((key) => {
          let k = objData[key];
          if (typeof k === 'object' || Array.isArray(k)) {
            k = JSON.stringify(k);
          }
          return { text: k };
        }),
      ];

      return {
        headers: keys.map((f) => convertToReadableFormat(f.replaceAll('_', ' '))),
        tableData: tableData,
      };
    }
  };
  const defaultLogComponent = (results) => {
    let headers = [
      { name: 'Date', width: '10%' },
      { name: 'Message', width: '90%' },
    ];
    let tableData = [];
    // logs is an array for the logs_execute_v2/logs tool result, but a string
    // preview for the fetch_logs agent envelope ({query, provider, logs, file_ref});
    // only map when it is actually an array.
    if (Array.isArray(results?.logs) && results.logs.length > 0) {
      let logsData = results?.logs;
      tableData = logsData.map((m) => {
        let dateTimestamp = Date.parse(m.timestamp);
        let rowData = [
          {
            component: <LogDate timestamp={dateTimestamp} log={m?.message} />,
          },

          {
            component: <Text value={m?.message} showAutoEllipsis />,
          },
        ];
        return rowData;
      });
    }
    return (
      <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
        <Grid item md={1}>
          <b>Provider -</b>
        </Grid>
        <Grid item md={11}>
          <Text value={results?.metadata?.provider || results?.provider} />
        </Grid>
        <Grid item md={1}>
          <b>Query -</b>
        </Grid>
        <Grid item md={11}>
          <Text value={results?.metadata?.query || results?.query} />
        </Grid>
        <CustomTable tableData={tableData} headers={headers} renderVertical={tableData?.length <= 1} />
      </Grid>
    );
  };

  const getToolResponseCard = function () {
    let toolName = props.toolCall.tool;
    if (toolName == 'TroubleshootPlanner' && props.toolCall?.log) {
      return (
        <Grid container sx={{ marginBottom: ds.space[2] }}>
          <MarkDowns data={props.toolCall?.response?.log ?? props.toolCall?.log} />
        </Grid>
      );
    } else if (toolName == 'planner' && (props.toolCall?.log || props.toolCall?.response_text)) {
      if (props.toolCall?.response_text) {
        try {
          let data = JSON.parse(props.toolCall?.response_text);

          if (Array.isArray(data)) {
            data.sort((a, b) => {
              const iterA = a.iteration || 0;
              const iterB = b.iteration || 0;
              if (iterA !== iterB) {
                return iterA - iterB;
              }
              if (a.tool === 'plan_update' && b.tool !== 'plan_update') {
                return -1;
              }
              if (a.tool !== 'plan_update' && b.tool === 'plan_update') {
                return 1;
              }
              return 0;
            });
          }

          const objectInfo = getTableData(data, true);
          if (objectInfo) {
            objectInfo.headers = objectInfo.headers.map((f) => {
              f = f.toLocaleLowerCase();
              if (f == 'id') {
                return {
                  width: '10%',
                  name: 'ID',
                };
              } else if (f == 'tool') {
                return {
                  width: '10%',
                  name: 'Tool',
                };
              } else if (f == 'plan') {
                return {
                  width: '40%',
                  name: 'Plan',
                };
              } else if (f == 'query') {
                return {
                  width: '40%',
                  name: 'Query',
                };
              }
              return f;
            });
          }
          return (
            <Grid container sx={{ marginBottom: ds.space[2] }}>
              <CustomTable
                tableData={objectInfo.tableData}
                headers={objectInfo.headers}
                totalRows={objectInfo.tableData.length}
                rowsPerPage={objectInfo.tableData.length}
              />
            </Grid>
          );
        } catch {
          return (
            <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
              <pre>{(props.toolCall?.response?.text || '').replace(/\\n/g, '\n')}</pre>{' '}
            </Grid>
          );
        }
      }
      return (
        <Grid
          container
          sx={{
            marginBottom: ds.space[2],
            '& p,& li': {
              fontSize: 'var(--ds-text-body-lg)',
              maxWidth: ds.space.mul(0, 395),
              color: 'var(--ds-blue-700)',
              m: `0 0 ${ds.space[3]} 0 !important`,
            },
          }}
        >
          <MarkDowns data={props.toolCall?.response?.log ?? props.toolCall?.log} />
        </Grid>
      );
    } else if (
      (toolName == 'PostgresQueryExecutor' ||
        toolName == 'postgres-debug' ||
        toolName == 'postgres_debug' ||
        toolName == 'postgres' ||
        toolName == 'postgres_query_execute' ||
        toolName == 'mysql-debug' ||
        toolName == 'mysql_debug' ||
        toolName == 'mysql' ||
        toolName == 'mysql_query_execute' ||
        toolName == 'queryEvents' ||
        toolName == 'executeEventsSql' ||
        toolName == 'events_execute' ||
        toolName == 'events' ||
        toolName == 'Events' ||
        toolName.startsWith('clickhouse')) &&
      props.toolCall?.response?.text
    ) {
      try {
        let events = [];
        try {
          events = JSON.parse(props.toolCall?.response?.text);
        } catch {
          <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
            <pre>{props.toolCall?.response?.text.replace(/\\n/g, '\n')}</pre>
          </Grid>;
        }

        if (Array.isArray(events) && events.length > 0) {
          const tableInfo = getTableData(events);

          const startIndex = currentPage * recordsPerPage;
          const endIndex = startIndex + recordsPerPage;
          const paginatedTableData = tableInfo.tableData.slice(startIndex, endIndex);

          return (
            <Grid container sx={{ marginBottom: ds.space[2] }}>
              {events?.every((e) => !e.cloud_account_id) ? (
                <Box
                  sx={{
                    maxWidth: ds.space.mul(2, 32),
                    overflowX: 'auto',
                    '@media (max-width: 1510px)': {
                      maxWidth: ds.space.mul(1, 220),
                    },
                    '@media (max-width: 1230px)': {
                      maxWidth: ds.space.mul(0, 260),
                    },
                  }}
                >
                  <CustomTable
                    tableData={paginatedTableData}
                    headers={tableInfo.headers}
                    totalRows={tableInfo.tableData.length}
                    rowsPerPage={recordsPerPage}
                    onPageChange={onPageChange}
                    pageNumber={currentPage + 1}
                    renderVertical={tableInfo?.tableData?.length <= 1}
                  />
                </Box>
              ) : (
                events?.map((e) => (
                  <React.Fragment key={e.id}>
                    <Grid item md={10} mb={ds.space[4]}>
                      <Link href={`/investigate?id=${e.id}&accountId=${e.cloud_account_id}`} target='_blank'>
                        {`${e.title},  Subject - ${e.subject_name},  Namespace - ${e.subject_namespace}`}
                      </Link>
                    </Grid>
                  </React.Fragment>
                ))
              )}
            </Grid>
          );
        }
        const objectInfo = getTableData1(events);
        if (objectInfo) {
          const startIndex = currentPage * recordsPerPage;
          const endIndex = startIndex + recordsPerPage;
          const paginatedObjectData = objectInfo.tableData.slice(startIndex, endIndex);

          return (
            <Grid container sx={{ marginBottom: ds.space[2] }}>
              <CustomTable
                tableData={paginatedObjectData}
                headers={objectInfo.headers}
                totalRows={objectInfo.tableData.length}
                rowsPerPage={recordsPerPage}
                onPageChange={onPageChange}
                pageNumber={currentPage + 1}
                renderVertical={objectInfo?.tableData?.length <= 1}
              />
            </Grid>
          );
        }
      } catch {
        // Handle JSON parsing error for events data
      }
    } else if ((toolName == 'queryPrometheus' || toolName == 'prometheus' || toolName == 'prometheus_execute') && props.toolCall?.response?.text) {
      try {
        let metrics = JSON.parse(props.toolCall?.response?.text);
        let metricsQueryObject = {};
        if (Array.isArray(metrics) && metrics.length > 0) {
          metricsQueryObject['PrometheusQuery'] = metrics;
        } else {
          metricsQueryObject = metrics;
          for (let key in metricsQueryObject) {
            let value = metricsQueryObject[key];
            if (typeof value === 'string') {
              metricsQueryObject[key] = JSON.parse(value);
            }
          }
        }

        return (
          <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
            {Object.keys(metricsQueryObject).map((key) => {
              return (
                <React.Fragment key={key}>
                  <Grid item md={12} mb={ds.space[4]}>
                    <Text value={key} sx={{ fontWeight: 'var(--ds-font-weight-medium)', wordBreak: 'break-word' }} />
                  </Grid>
                  {metricsQueryObject[key]?.map((e, i) => {
                    return (
                      <React.Fragment key={`${key}-${i}`}>
                        {e.metric && Object.keys(e.metric).length > 0 && (
                          <Grid item md={10} mb={ds.space[4]}>
                            <Typography
                              sx={{
                                marginBottom: ds.space[2],
                                fontSize: 'var(--ds-text-body-lg)',
                                color: 'var(--ds-blue-700)',
                                wordBreak: 'break-word',
                              }}
                            >
                              {JSON.stringify(e.metric ?? {})}
                            </Typography>
                          </Grid>
                        )}
                        <Grid item md={3} mb={ds.space[4]}>
                          <Text value={`Min:${e.stats.min}`} sx={{ marginBottom: ds.space[2] }} />
                        </Grid>
                        <Grid item md={3} mb={ds.space[4]}>
                          <Text value={`Max:${e.stats.max}`} sx={{ marginBottom: ds.space[2] }} />
                        </Grid>
                        <Grid item md={3} mb={ds.space[4]}>
                          <Text value={`Avg:${e.stats.avg}`} sx={{ marginBottom: ds.space[2] }} />
                        </Grid>
                        <Grid item md={3} mb={ds.space[4]}>
                          <Text value={`P99:${e.stats.p99}`} sx={{ marginBottom: ds.space[2] }} />
                        </Grid>
                        {e.values?.length > 1 ? (
                          <Grid item md={12} mb={ds.space[4]}>
                            <Chart.Line data={e.values} labels={e.timestamps} />
                          </Grid>
                        ) : (
                          <>
                            {e.values?.[0] && (
                              <Grid item md={12}>
                                <Text value={`Value: ${e.values?.[0]}`} sx={{ fontWeight: 'var(--ds-font-weight-medium)' }} />
                              </Grid>
                            )}
                          </>
                        )}
                        {i != metricsQueryObject[key].length - 1 && (
                          <Grid item md={12} mb={ds.space[4]}>
                            <Divider />
                          </Grid>
                        )}
                      </React.Fragment>
                    );
                  })}
                </React.Fragment>
              );
            })}
          </Grid>
        );
      } catch {
        <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
          <pre>{props.toolCall?.response?.text.replace(/\\n/g, '\n')}</pre>
        </Grid>;
      }
    } else if (
      (toolName == 'queryTraces' ||
        toolName == 'traces' ||
        toolName == 'recommendations' ||
        toolName == 'executeRecommendationSql' ||
        toolName == 'recommendation_execute' ||
        toolName == 'postgres_debug' ||
        toolName == 'postgres' ||
        toolName == 'postgres_execute' ||
        toolName == 'queryPostgres' ||
        toolName == 'PostgresQueryExecutor' ||
        toolName == 'postgres_query_execute' ||
        toolName == 'mysql_debug' ||
        toolName == 'mysql' ||
        toolName == 'mysql_execute' ||
        toolName == 'queryMysql' ||
        toolName == 'MysqlQueryExecutor' ||
        toolName == 'mysql_query_execute' ||
        toolName == 'getResourceTraces' ||
        toolName == 'traces_execute' ||
        toolName == 'security' ||
        toolName == 'security_execute') &&
      props.toolCall?.response?.text
    ) {
      try {
        let traces = JSON.parse(props.toolCall?.response?.text);
        let headers = [];
        let tableData = [];
        if (traces.length > 0) {
          headers = Object.keys(traces[0]);
        }
        tableData = traces.map((t) => {
          let rowData = [];
          for (let h of headers) {
            rowData.push({
              component: <Text value={t[h]} showAutoEllipsis sx={{ minWidth: ds.space.mul(1, 15) }} />,
            });
          }
          return rowData;
        });

        const startIndex = currentPage * recordsPerPage;
        const endIndex = startIndex + recordsPerPage;
        const paginatedData = tableData.slice(startIndex, endIndex);

        return (
          <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
            <Box
              sx={{
                maxWidth: ds.space.mul(2, 32),
                overflowX: 'auto',
                '@media (max-width: 1510px)': {
                  maxWidth: ds.space.mul(1, 220),
                },
                '@media (max-width: 1230px)': {
                  maxWidth: ds.space.mul(0, 260),
                },
              }}
            >
              <CustomTable
                tableData={paginatedData}
                headers={Object.keys(traces[0] ?? {}).map((header) => header.replaceAll('_', ' '))}
                rowsPerPage={recordsPerPage}
                onPageChange={onPageChange}
                pageNumber={currentPage + 1}
                totalRows={tableData.length}
                renderVertical={tableData?.length <= 1}
              />
            </Box>
          </Grid>
        );
      } catch {
        // Handle JSON parsing error for traces/events data
        if (props.toolCall?.response?.text) {
          return (
            <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
              <pre>{props.toolCall?.response?.text.replace(/\\n/g, '\n')}</pre>
            </Grid>
          );
        }
      }
    } else if (toolName == 'GetSecurityIssues') {
      try {
        let traces = JSON.parse(props.toolCall?.response?.text);
        return <KubernetesSecurityDetails llmTableData={traces} disableInfographic={true} kubernetes={{ id: props?.accountId }} />;
      } catch {
        // Handle JSON parsing error for security issues data
        if (props.toolCall?.response?.text) {
          return (
            <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
              <pre>{props.toolCall?.response?.text.replace(/\\n/g, '\n')}</pre>
            </Grid>
          );
        }
      }
    } else if ((toolName == 'queryLoki' || toolName == 'loki' || toolName == 'loki_execute') && props.toolCall?.response?.text) {
      try {
        let results = JSON.parse(props.toolCall?.response?.text);
        if (results?.result?.length > 0) {
          let logsData = results?.result[0]?.values;
          let headers = [
            { name: 'Date', width: '10%' },
            { name: 'Message', width: '90%' },
          ];
          let tableData = [];
          tableData = logsData.map((m) => {
            let dateTimestamp = parseInt(m[0]) / 1000000;

            let rowData = [
              {
                component: <LogDate timestamp={dateTimestamp} log={m?.[1]} />,
              },

              {
                component: <Text value={m[1]} showAutoEllipsis />,
              },
            ];
            return rowData;
          });

          return (
            <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
              <CustomTable tableData={tableData} headers={headers} renderVertical={tableData?.length <= 1} />
            </Grid>
          );
        }
      } catch {
        return (
          <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
            <pre>{props.toolCall?.response?.text.replace(/\\n/g, '\n')}</pre>
          </Grid>
        );
      }
    } else if ((toolName == 'queryES' || toolName == 'es' || toolName == 'elastic_search_execute') && props.toolCall?.response?.text) {
      try {
        let results = JSON.parse(props.toolCall?.response?.text);
        if (results?.result?.length > 0) {
          let logsData = results?.result;
          let tableData = mapToTableData(logsData);
          return (
            <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
              <KubernetesTable
                id={'k8s-logs'}
                totalRows={tableData.length}
                data={tableData}
                headers={[{ name: 'Date', width: '20%' }, { name: 'Message', width: '80%' }, '']}
                rowsPerPage={tableData.length}
                showExpandable={true}
                expandable={{
                  tabs: [
                    {
                      text: 'Log Details',
                      value: 0,
                      key: 'logstash-log',
                    },
                  ],
                }}
                onPageChange={undefined}
                onSortChange={undefined}
              />
            </Grid>
          );
        }
      } catch {
        return (
          <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
            <pre>{props.toolCall?.response?.text.replace(/\\n/g, '\n')}</pre>
          </Grid>
        );
      }
    } else if (
      (toolName == 'KubectlExecutor' || toolName == 'k8s' || toolName == 'kubectl' || toolName == 'kubectl_execute') &&
      props.toolCall?.response?.text
    ) {
      try {
        let results = JSON.parse(props.toolCall?.response?.text);
        return (
          <>
            {results.stdout ? (
              <Grid
                container
                sx={{
                  marginBottom: ds.space[2],
                  fontSize: 'var(--ds-text-body-lg)',
                  color: 'var(--ds-blue-700)',
                  wordBreak: 'break-word',
                  pre: {
                    textWrap: 'inherit',
                  },
                }}
              >
                <pre>{results.stdout.replace(/\\n/g, '\n') || results.stderr.replace(/\\n/g, '\n')}</pre>
              </Grid>
            ) : null}
          </>
        );
      } catch {
        return (
          <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
            <pre>{props.toolCall?.response?.text.replace(/\\n/g, '\n')}</pre>
          </Grid>
        );
      }
    } else if ((toolName == 'search_docs' || toolName == 'docs' || toolName == 'docs_agent') && props.toolCall?.response?.text) {
      try {
        let results = JSON.parse(props.toolCall?.response?.text) || [];
        results = results.map((r, i) => {
          r.index = i;
          return r;
        });

        return (
          <>
            {results
              ? results?.map((r) => {
                  return (
                    <React.Fragment key={r.index}>
                      <MarkDowns data={r.PageContent} sx={{ width: '100%' }} />
                      <Divider style='dashed' color='var(--ds-gray-300)' sx={{ my: ds.space[3] }} />
                    </React.Fragment>
                  );
                })
              : null}
          </>
        );
      } catch {
        // Handle JSON parsing error for docs data
      }
    } else if (
      (toolName == 'aws' ||
        toolName == 'aws_execute' ||
        toolName == 'gcloud' ||
        toolName == 'gcloud_execute' ||
        toolName == 'azure' ||
        toolName == 'azure_execute') &&
      props.toolCall?.response?.text
    ) {
      try {
        return <pre>{props.toolCall?.response?.text}</pre>;
      } catch {
        // Handle error in parsing aws/gcloud/azure data
      }
    } else if (
      (toolName == 'rabbit_execute' || toolName == 'rabbitmq' || toolName == 'rabbitmq_execute' || toolName == 'redis_command_executer') &&
      props.toolCall?.response?.text
    ) {
      try {
        let data = props.toolCall?.response?.text;
        try {
          data = JSON.parse(data);
          data = data?.stdout || data?.stderr;
        } catch {
          return (
            <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
              <pre>{props.toolCall?.response?.text.replace(/\\n/g, '\n')}</pre>
            </Grid>
          );
        }

        return (
          <>
            <pre> {data}</pre>
          </>
        );
      } catch {
        // Handle error in parsing rabbitmq data
      }
    } else if (
      (toolName == 'redis_execute' ||
        toolName == 'redis' ||
        toolName == 'redis_executor' ||
        toolName == 'redis_command_executor' ||
        toolName == 'redis_command_executer') &&
      props.toolCall?.response?.text
    ) {
      try {
        let data = props.toolCall?.response?.text;
        try {
          data = JSON.parse(data);
          data = data?.stdout || data?.stderr;
        } catch {
          return (
            <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)', color: 'var(--ds-blue-700)' }}>
              <pre>{props.toolCall?.response?.text.replace(/\\n/g, '\n')}</pre>
            </Grid>
          );
        }

        return (
          <>
            <pre> {data}</pre>
          </>
        );
      } catch {
        // Handle error in parsing redis data
      }
    } else if (toolName == 'followup-question') {
      // Followup interactivity (textarea / option buttons / multi-select footer) lives in
      // the bottom-anchored FollowupSheet now. Inline only renders a compact, read-only
      // summary so the user can scroll back through the timeline and see what they were
      // asked and how they answered.
      let messageConfig = {};
      if (props.toolCall?.response?.message_config) {
        try {
          const mc = props.toolCall.response.message_config;
          messageConfig = typeof mc === 'string' ? JSON.parse(mc) : mc;
        } catch {
          // message_config may already be a parsed object from DB view JSON aggregation
        }
      }

      const status = props.toolCall?.response?.status;
      const isCompleted = status === 'COMPLETED';
      const isExpired = status === 'TERMINATED' || status === 'KILLED' || status === 'FAILED';
      const rawResponse = props.toolCall?.response?.text || '';
      // multi_select stores the answer as a JSON-stringified array; render as a friendly
      // comma-separated list so the user sees the actual selections rather than JSON syntax.
      let displayResponse = rawResponse;
      if (rawResponse && messageConfig.followupType === 'multi_select') {
        try {
          const parsed = JSON.parse(rawResponse);
          if (Array.isArray(parsed)) {
            displayResponse = parsed.join(', ');
          }
        } catch {
          // keep raw text
        }
      }

      return (
        <Box sx={{ pt: 0, minWidth: 0, overflow: 'hidden' }}>
          {/* Only show the full question text inline once it's answered (or terminated) — while
              the user is still being asked, the bottom FollowupSheet owns the question display
              so we don't duplicate (and potentially explode) huge prompts in two places. */}
          {(isCompleted || isExpired) && messageConfig.question && (
            <Box
              sx={{
                fontSize: 'var(--ds-text-body)',
                color: 'var(--ds-gray-700)',
                lineHeight: 1.45,
                mb: ds.space.mul(0, 3),
                '& p': { margin: 0 },
                '& code': {
                  fontFamily: ds.font.mono,
                  fontSize: 'var(--ds-text-small)',
                  background: 'var(--ds-background-200)',
                  padding: `${ds.space[0]} ${ds.space[1]}`,
                  borderRadius: ds.radius.sm,
                },
              }}
            >
              <MarkDowns data={unwrapTypedValueString(messageConfig.question)} />
            </Box>
          )}
          {isCompleted && displayResponse && (
            <Box
              sx={{
                mt: 0,
                mb: ds.space[2],
                pr: ds.space[1],
                display: 'flex',
                alignItems: 'center',
                flexWrap: 'nowrap',
                gap: ds.space.mul(0, 5),
                minWidth: 0,
              }}
            >
              <Box
                component='span'
                sx={{
                  fontSize: 'var(--ds-text-body)',
                  color: 'var(--ds-brand-400)',
                  fontWeight: 'var(--ds-font-weight-medium)',
                  flexShrink: 0,
                }}
              >
                You replied
              </Box>
              <Tooltip
                title={
                  <Box
                    sx={{
                      fontFamily: ds.font.mono,
                      fontSize: 'var(--ds-text-caption)',
                      whiteSpace: 'pre-wrap',
                      wordBreak: 'break-word',
                      maxHeight: ds.space.mul(2, 10),
                      overflow: 'auto',
                    }}
                  >
                    {displayResponse}
                  </Box>
                }
                tooltipStyle={{ maxWidth: ds.space.mul(1, 120) }}
              >
                <Box
                  sx={{
                    display: 'inline-flex',
                    alignItems: 'center',
                    gap: ds.space.mul(0, 3),
                    paddingTop: `${ds.space[0]} !important`,
                    paddingBottom: `${ds.space[0]} !important`,
                    paddingLeft: `${ds.space.mul(0, 5)} !important`,
                    paddingRight: `${ds.space.mul(0, 5)} !important`,
                    minHeight: ds.space.mul(0, 10),
                    lineHeight: 1.3,
                    // Green (success) pill — a clear "answer received & processed" signal,
                    // distinct from the neutral/info blue used elsewhere. CheckIcon below
                    // inherits this `color`, so the tick turns green too.
                    background: 'var(--ds-green-100)',
                    borderRadius: ds.radius.pill,
                    fontSize: 'var(--ds-text-small)',
                    fontWeight: 'var(--ds-font-weight-semibold)',
                    color: 'var(--ds-green-600)',
                    flex: '0 1 auto',
                    minWidth: 0,
                    maxWidth: '100%',
                    overflow: 'hidden',
                    boxSizing: 'border-box',
                    cursor: 'default',
                  }}
                >
                  <CheckIcon sx={{ fontSize: 'var(--ds-text-small)', flexShrink: 0 }} />
                  <Box
                    component='span'
                    sx={{
                      minWidth: 0,
                      overflow: 'hidden',
                      textOverflow: 'ellipsis',
                      whiteSpace: 'nowrap',
                    }}
                  >
                    {displayResponse}
                  </Box>
                </Box>
              </Tooltip>
            </Box>
          )}
          {!isCompleted && !isExpired && (
            <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)', fontStyle: 'italic' }}>
              ↓ Answer this question in the input below
            </Typography>
          )}
          {isExpired && (
            <Typography sx={{ fontSize: 'var(--ds-text-small)', color: 'var(--ds-gray-500)', fontStyle: 'italic' }}>
              Conversation was terminated. This question was not answered.
            </Typography>
          )}
        </Box>
      );
    } else if (toolName?.toLocaleLowerCase()?.includes('logs') && props.toolCall?.response?.text) {
      try {
        let results = JSON.parse(props.toolCall?.response?.text);
        return defaultLogComponent(results);
      } catch {
        return (
          <Grid container sx={{ marginBottom: ds.space[2], fontSize: 'var(--ds-text-body-lg)' }}>
            <MarkDowns data={props.toolCall?.response?.text} />
          </Grid>
        );
      }
    } else if (toolName == 'LLM' || toolName == 'llm') {
      let data = props.toolCall?.response_text ?? props.toolCall?.response?.text;
      return (
        <SummaryBlock
          hideTitle
          sx={{
            display: 'flex',
            alignItems: 'flex-end',
            backgroundColor: 'var(--ds-background-100)',
            mt: ds.space.mul(0, 5),
            py: ds.space.mul(0, 5),
            px: ds.space[4],
            bottom: ds.space.mul(0, 9),
            borderColor: 'white',
          }}
        >
          {<MarkDowns data={data?.replace(/^:/, '')} sx={{ width: '100%' }} />}
        </SummaryBlock>
      );
    } else if (toolName == 'crawl_execute' || toolName == 'crawl') {
      let data = props.toolCall?.response_text ?? props.toolCall?.response?.text;
      return (
        <SummaryBlock
          hideTitle
          sx={{
            display: 'flex',
            alignItems: 'flex-end',
            backgroundColor: 'var(--ds-background-100)',
            mt: ds.space.mul(0, 5),
            py: ds.space.mul(0, 5),
            px: ds.space[4],
            bottom: ds.space.mul(0, 9),
            borderColor: 'white',
          }}
        >
          {<MarkDowns data={data?.replace(/^:/, '')} sx={{ width: '100%' }} />}
        </SummaryBlock>
      );
    } else if (toolName == 'service_dependency_graph' || toolName == 'service_dependency_graph_execute') {
      let data = props.toolCall?.response_text ?? props.toolCall?.response?.text;
      return (
        <SummaryBlock
          hideTitle
          sx={{
            display: 'flex',
            alignItems: 'flex-end',
            backgroundColor: 'var(--ds-background-100)',
            mt: ds.space.mul(0, 5),
            py: ds.space.mul(0, 5),
            px: ds.space[4],
            bottom: ds.space.mul(0, 9),
            borderColor: 'white',
          }}
        >
          {<MarkDowns data={data?.replace(/^:/, '')} sx={{ width: '100%' }} />}
        </SummaryBlock>
      );
    }

    let markdownResponse = props.toolCall?.response?.text?.replace(/^:/, '');
    try {
      let parsedObject = JSON.parse(markdownResponse);
      //valid json
      markdownResponse = JSON.stringify(parsedObject, null, 2);
      markdownResponse = '```json\n' + markdownResponse + '\n```';
    } catch {
      //ignore
    }
    return <MarkDowns data={markdownResponse} sx={{ width: '100%' }} />;
  };

  let agentRequest = props.toolCall.text;
  if (agentRequest?.includes('"command"')) {
    try {
      agentRequest = JSON.parse(agentRequest)?.command;
    } catch {
      // ignore
    }
  }

  // Helper function to get unique references count
  const rawReferences = React.useMemo(() => {
    if (!props.toolCall.references) {
      return [];
    }
    if (typeof props.toolCall.references === 'string') {
      try {
        return JSON.parse(props.toolCall.references);
      } catch {
        return [];
      }
    }
    return Array.isArray(props.toolCall.references) ? props.toolCall.references : [];
  }, [props.toolCall.references]);
  // The answer's sources include every query step it ran; each opens that step.
  const parsedReferences = rawReferences;
  const openStep = props.onNavigateToTask
    ? (rowId) => props.onNavigateToTask(props.groupIndex, null, { rowId: String(rowId).toLowerCase() })
    : undefined;

  const getUniqueReferencesCount = (references) => uniqueReferences(references).length;

  const aiCreateFeedback = async (createFeedbackObject) => {
    if (props.toolCall.id) {
      await apiAskNudgebee.createAiFeedback({
        session_id: props.toolCall.id,
        module: 'new-investigation',
        question: props.generateQuestionText,
        llm_response: '',
        user_corrected_response: '',
        additional_notes: createFeedbackObject.type == 'thumbs_up' ? 'User liked the Response' : createFeedbackObject.message,
        conversation_id: props.sessionId || props.conversationId || props.toolCall.id,
        cloud_account_id: props.accountId,
        useful: createFeedbackObject.type == 'thumbs_up',
      });
      // Mirror the vote into Memory's Decisions layer so the next chat sees
      // which root causes this user has accepted or rejected. The subject is
      // derived server-side from the answer being voted on — sending the
      // question instead recorded decisions like "hi: user thumbs-up on RCA".
      // Fire-and-forget — feedback is the user-facing success path.
      const isPositive = createFeedbackObject.type == 'thumbs_up';
      if (props.toolCall?.id && !isOSSDeploymentMode()) {
        decisionsRecord({
          decisionType: isPositive ? 'root_cause_agreed' : 'root_cause_disagreed',
          rationale: isPositive ? 'user thumbs-up on RCA' : createFeedbackObject.message || 'user thumbs-down on RCA',
          messageId: props.toolCall.id,
          accountId: props.accountId,
          conversationId: props.conversationId,
        }).catch(() => {
          // Memory write is best-effort; never block feedback toast.
        });
      }
    }
  };

  return (
    <Grid container sx={{ scrollBehavior: 'unset', padding: 0 }}>
      {/* Duration for acknowledgment is now shown in the header right side */}
      {(props.toolCall.type == 'response' || props.toolCall.type == 'error') && (
        <Grid
          item
          md={12}
          sx={{
            fontFamily: ds.font.display,
            fontWeight: 'var(--ds-font-weight-medium)',
            lineHeight: '20px',
            color: 'var(--ds-gray-700)',
            wordBreak: 'break-word',
          }}
        >
          <Box key={'index'} fontSize={'var(--ds-text-small)'} fontWeight={ds.weight.regular} color={'var(--ds-gray-700)'}>
            <LLMAnswerRenderer
              toolCall={props.toolCall}
              messages={props.messages}
              onNavigateToTask={props.onNavigateToTask}
              groupIndex={props.groupIndex}
            />
          </Box>
          {props.toolCall.type == 'response' && !props.isResponseInProgress && (
            <SavedMemoryLine key={props.toolCall.id} metadata={props.toolCall.metadata} messageId={props.toolCall.id} />
          )}
          <Box display={'flex'} alignItems={'center'} justifyContent={'space-between'} mt={ds.space[3]}>
            {props.toolCall.type == 'response' && !props.isResponseInProgress && (
              <>
                <Box display={'flex'} alignItems={'center'} gap={ds.space.mul(0, 5)}>
                  {canOpenAsDashboard && (
                    <Button
                      tone='secondary'
                      size='sm'
                      icon={<DashboardOutlinedIcon sx={{ fontSize: 18 }} />}
                      onClick={handleOpenAsDashboard}
                      id='nubi-open-as-dashboard-btn'
                      data-testid='nubi-open-as-dashboard-btn'
                    >
                      Open as dashboard
                    </Button>
                  )}
                  <Button
                    tone='ghost'
                    size='sm'
                    icon={<SafeIcon src={ShareIconBlue} alt='share icon' width={20} height={20} />}
                    onClick={props.handleShare}
                  />

                  <CopyButton text={props.toolCall.text} size='sm' />

                  <Button
                    tone='ghost'
                    size='sm'
                    aria-label='Download conversation JSON'
                    tooltip='Download conversation JSON'
                    icon={<FileDownloadIcon sx={{ fontSize: 20, color: 'var(--ds-blue-600)' }} />}
                    onClick={handleDownloadConversation}
                  />

                  {parsedReferences.length > 0 && (
                    <>
                      <Box sx={{ borderLeft: '1px solid var(--ds-gray-200)', height: ds.space.mul(1, 5), mx: ds.space[1] }} />
                      <Box
                        role='button'
                        tabIndex={0}
                        onMouseEnter={(e) => setReferencesAnchorEl(e.currentTarget)}
                        onClick={(e) => setReferencesAnchorEl(e.currentTarget)}
                        onKeyDown={(e) => {
                          if (e.key === 'Enter' || e.key === ' ') {
                            e.preventDefault();
                            setReferencesAnchorEl(e.currentTarget);
                          }
                        }}
                        sx={{
                          display: 'flex',
                          alignItems: 'center',
                          gap: ds.space.mul(0, 3),
                          cursor: 'pointer',
                          py: ds.space[1],
                          px: ds.space[2],
                          borderRadius: ds.radius.sm,
                          transition: 'all 0.2s ease',
                          '&:hover': {
                            backgroundColor: 'var(--ds-gray-alpha-100)',
                          },
                        }}
                      >
                        <Typography
                          sx={{
                            fontSize: 'var(--ds-text-body)',
                            fontWeight: 'var(--ds-font-weight-medium)',
                            color: 'var(--ds-blue-500)',
                            fontFamily: ds.font.display,
                          }}
                        >
                          {getUniqueReferencesCount(parsedReferences)} source
                          {getUniqueReferencesCount(parsedReferences) !== 1 ? 's' : ''}
                        </Typography>
                        {parsedReferences.some((r) => r.type === 'file') && (
                          <FileDownloadIcon sx={{ fontSize: 'var(--ds-text-title)', color: 'var(--ds-blue-600)', ml: ds.space[0] }} />
                        )}
                      </Box>
                    </>
                  )}
                </Box>

                {/* Right side: Feedback */}
                <Box display={'flex'} alignItems={'center'} gap={ds.space[2]}>
                  <FeedbackComponent iconOnly onFeedbackSubmit={(feedbackObject) => aiCreateFeedback(feedbackObject)} sentFeedback={sentFeedback} />
                </Box>
              </>
            )}
          </Box>
        </Grid>
      )}
      {props.toolCall.type != 'response' && props.toolCall.type != 'error' && toolName && (
        <>
          {agentRequest ? (
            <>
              <Grid item md={12}>
                {props.toolCall.type !== 'followup-question' && (
                  <Divider
                    style='dashed'
                    color='var(--ds-gray-300)'
                    sx={{ mt: ds.space[1], mb: ds.space.mul(1, 5), mx: 'auto', maxWidth: ds.space.mul(0, 427) }}
                  />
                )}
                <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between' }}>
                  {props.toolCall.type !== 'followup-question' && (
                    <Text
                      value={'Agent - ' + toolName + ''}
                      sx={{
                        fontWeight: 'var(--ds-font-weight-regular)',
                        mb: ds.space[1],
                        fontFamily: ds.font.sans,
                        fontSize: 'var(--ds-text-body)',
                        borderBottom: `1px dashed var(--ds-gray-300)`,
                        borderImage: `repeating-linear-gradient(to right, 1 0, 1 10px, transparent 10px, transparent 20px) 10%`,
                      }}
                    />
                  )}
                  <Box sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2] }}>
                    {props.agentTokenData && <AgentTokenUsage agentData={props.agentTokenData} />}
                    {parsedReferences.length > 0 && (
                      <Box
                        role='button'
                        tabIndex={0}
                        onMouseEnter={(e) => setReferencesAnchorEl(e.currentTarget)}
                        onClick={(e) => setReferencesAnchorEl(e.currentTarget)}
                        onKeyDown={(e) => {
                          if (e.key === 'Enter' || e.key === ' ') {
                            e.preventDefault();
                            setReferencesAnchorEl(e.currentTarget);
                          }
                        }}
                        sx={{
                          display: 'flex',
                          alignItems: 'center',
                          gap: ds.space.mul(0, 3),
                          cursor: 'pointer',
                          py: ds.space[1],
                          px: ds.space[2],
                          borderRadius: ds.radius.sm,
                          transition: 'all 0.2s ease',
                          '&:hover': {
                            backgroundColor: 'var(--ds-gray-alpha-100)',
                          },
                        }}
                      >
                        <Typography
                          sx={{
                            fontSize: 'var(--ds-text-body)',
                            fontWeight: 'var(--ds-font-weight-medium)',
                            color: 'var(--ds-blue-500)',
                            fontFamily: ds.font.display,
                          }}
                        >
                          {getUniqueReferencesCount(parsedReferences)} source
                          {getUniqueReferencesCount(parsedReferences) !== 1 ? 's' : ''}
                        </Typography>
                        {parsedReferences.some((r) => r.type === 'file') && (
                          <FileDownloadIcon sx={{ fontSize: 'var(--ds-text-title)', color: 'var(--ds-blue-600)', ml: ds.space[0] }} />
                        )}
                      </Box>
                    )}
                    <Duration createdAt={props.toolCall.created_at} updatedAt={props.toolCall.updated_at} />
                  </Box>
                </Box>
              </Grid>
              {props.toolCall.type !== 'followup-question' && (
                <Grid item md={10}>
                  <Typography
                    sx={{
                      marginBottom: ds.space[3],
                      color: 'var(--ds-blue-700)',
                      fontSize: 'var(--ds-text-small)',
                      wordBreak: 'break-all',
                    }}
                  >
                    {agentRequest}
                  </Typography>
                </Grid>
              )}

              {props.toolCall.toolParameters?.command && (
                <>
                  <Grid item md={12} mt={ds.space[4]}>
                    <Text
                      value={'Command'}
                      sx={{ fontWeight: 'var(--ds-font-weight-regular)', mb: ds.space[1], fontFamily: ds.font.sans, fontSize: 'var(--ds-text-body)' }}
                    />
                  </Grid>
                  <Grid item md={12}>
                    <Box
                      sx={{
                        '& *': {
                          color: `${'var(--ds-blue-700)'} !important`,
                          fontSize: 'var(--ds-text-small) !important',
                          padding: '0 !important',
                        },
                        '& p, & div, & span, & code': {
                          color: `${'var(--ds-blue-700)'} !important`,
                          fontSize: 'var(--ds-text-small) !important',
                          fontFamily: 'Roboto !important',
                          padding: '0 !important',
                        },
                      }}
                    >
                      <MarkDowns
                        data={
                          typeof props.toolCall.toolParameters?.command === 'object'
                            ? JSON.stringify(props.toolCall.toolParameters?.command)
                            : props.toolCall.toolParameters?.command
                        }
                        sx={{ wordBreak: 'break-all', width: '100%', padding: 0 }}
                      />
                    </Box>
                  </Grid>
                </>
              )}

              {props.toolCall.type !== 'followup-question' && (
                <Grid item md={10} mt={ds.space[3]}>
                  <Box sx={{ display: 'flex', alignItems: 'center', justifyContent: 'flex-start', width: '100%', gap: ds.space[2] }}>
                    <Text
                      value='Agent Response'
                      sx={{ fontWeight: 'var(--ds-font-weight-regular)', mb: ds.space[1], fontFamily: ds.font.sans, fontSize: 'var(--ds-text-body)' }}
                    />
                    <CopyButton
                      text={
                        props.toolCall?.response?.text || props.toolCall?.response_text || JSON.stringify(props.toolCall?.response || {}, null, 2)
                      }
                      size='sm'
                    />
                  </Box>
                </Grid>
              )}
            </>
          ) : null}
          <Grid
            item
            md={12}
            sx={{
              '& p, & li': {
                fontSize: 'var(--ds-text-small)',
                lineHeight: '22px',
                color: 'var(--ds-blue-700)',
                fontFamily: ds.font.display,
              },
            }}
          >
            <Box
              sx={{
                '& *': {
                  color: `${'var(--ds-blue-700)'} !important`,
                  fontSize: 'var(--ds-text-small) !important',
                },
                '& p, & div, & span, & code': {
                  color: `${'var(--ds-blue-700)'} !important`,
                  fontSize: 'var(--ds-text-small) !important',
                  fontFamily: 'Roboto !important',
                  padding: 0,
                },
              }}
            >
              {getToolResponseCard()}
            </Box>
          </Grid>
        </>
      )}
      {/* References Popover */}
      {parsedReferences.length > 0 && (
        <ReferencesPopover
          anchorEl={referencesAnchorEl}
          open={Boolean(referencesAnchorEl)}
          onClose={() => setReferencesAnchorEl(null)}
          references={parsedReferences}
          accountId={props.accountId}
          conversationId={props.conversationId}
          onOpenStep={openStep}
        />
      )}
    </Grid>
  );
};

KubernetesLLMRequestResponse.propTypes = {
  toolCall: PropTypes.object,
  isResponseInProgress: PropTypes.bool,
  generateQuestionText: PropTypes.string,
  accountId: PropTypes.string,
  handleShare: PropTypes.func,
  sessionId: PropTypes.string,
  conversationId: PropTypes.string,
  agentTokenData: PropTypes.object,
  selectedModel: PropTypes.object,
  followupReadOnlyKey: PropTypes.string,
  conversationJson: PropTypes.object,
  feedback: PropTypes.shape({
    submitted: PropTypes.bool,
    isPositive: PropTypes.bool,
    message: PropTypes.string,
  }),
  feedbackManagedExternally: PropTypes.bool,
};

export default KubernetesLLMRequestResponse;
