import CustomTable2 from '@shared/tables/CustomTable2';
import { getTableData3 } from './util';
import { titleCase } from '@lib/formatter';
import LogsIcon from '@assets/investigation/logs-blue.svg';
import { safeJSONParse, snakeToTitleCase } from 'src/utils/common';
import { ArgocdIcon } from '@assets';
import { isAuthoredEvidence } from './authoredEvidence';

class ShowingObjectCard {
  constructor(evidenceData, _event, index) {
    this.id = `ShowingObjectCard_${index}`;
    // A title an automation author typed is shown as written. Enricher titles and action names
    // are identifiers, so those are title-cased.
    this.text =
      (evidenceData?.additional_info?.actual_action_name === 'workflow_evidence'
        ? evidenceData?.additional_info?.title
        : titleCase(evidenceData?.additional_info?.title || snakeToTitleCase(evidenceData?.additional_info?.action_name))) || `Diagnostic Summary`;
    this.icon = evidenceData?.additional_info?.action_name == 'argocd_app_history' ? ArgocdIcon : LogsIcon;
    this.resolveButton = false;
    this.insightData = [];
    this.renderContent = false;
    this.enricherData = evidenceData;
    this.tableData = {};
    this.disabled = evidenceData?.additional_info?.status == 'skipped';
    // Automation-written JSON evidence says so in its header, linking to the run
    // when there was one. Enricher evidence carries neither and renders as before.
    this.sourceWorkflow = evidenceData?.additional_info?.source_workflow;
    this.authoredByAutomation = isAuthoredEvidence(evidenceData);
  }

  canRenderContent = async () => {
    if (this.enricherData) {
      const parsedData = safeJSONParse(this.enricherData.data);
      if (parsedData) {
        const { headers, convertedJson2 } = getTableData3(parsedData);
        this.renderContent = true;
        this.tableData = {
          headers: headers?.map((g) => snakeToTitleCase(g)),
          tableData: convertedJson2,
        };
        if (this.enricherData?.insight?.length > 0) {
          this.insightData = this.enricherData.insight;
        }
      }
    }
    return this.renderContent;
  };

  getHighLightsData = () => {
    return this.insightData;
  };

  getContentComponents = () => {
    return [() => this.renderTableData(this.tableData)];
  };

  renderTableData = (tableData) => {
    return (
      <CustomTable2
        tableData={tableData?.tableData}
        headers={tableData?.headers}
        totalRows={tableData?.tableData?.length}
        rowsPerPage={tableData?.tableData?.length}
      />
    );
  };
}

export default ShowingObjectCard;
