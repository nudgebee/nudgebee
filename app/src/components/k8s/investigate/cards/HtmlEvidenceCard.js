// HtmlEvidenceCard.js
import DescriptionIcon from '@assets/investigation/description-icon.svg';
import HtmlEvidenceFrame from './HtmlEvidenceFrame';
import { isAuthoredEvidence } from './authoredEvidence';

// An html card an automation attached, such as an alert email as its sender
// formatted it. Drawn only inside HtmlEvidenceFrame's sandbox, never into the page.
class HtmlEvidenceCard {
  constructor(data, index) {
    this.id = `HtmlEvidenceCard_${index}`;
    this.text = data?.title || 'Automation Evidence';
    this.icon = DescriptionIcon;
    this.resolveButton = false;
    this.enricherData = data;
    this.disabled = data?.additional_info?.status == 'skipped';
    this.sourceWorkflow = data?.additional_info?.source_workflow;
    this.authoredByAutomation = isAuthoredEvidence(data);
  }

  async canRenderContent() {
    const html = this.enricherData?.data;
    return typeof html === 'string' && html.trim() !== '';
  }

  getHighLightsData = () => {
    return this.enricherData?.insight || [];
  };

  getContentComponents = () => {
    return [() => <HtmlEvidenceFrame html={this.enricherData.data} title={this.text} />];
  };
}

export default HtmlEvidenceCard;
