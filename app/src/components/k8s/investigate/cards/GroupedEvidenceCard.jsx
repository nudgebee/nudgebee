import { useState } from 'react';
import { Box } from '@mui/material';
import { Toggle } from '@ui/Toggle';

const SEVERITY_RANK = { Critical: 3, High: 2, Info: 1 };

// Cards an automation wrote as views of the same thing (an alert email as a summary
// and as sent), shown as one card with a switch between them. Each member is the
// card the page would otherwise have drawn on its own, so every view renders exactly
// as before, including the html one inside its sandbox.
class GroupedEvidenceCard {
  // members: [{ card, evidence }] in the event's order; the first is shown first.
  constructor(members, event, groupKey) {
    const first = members[0];
    this.id = `GroupedEvidenceCard_${event?.id ?? ''}_${groupKey}`;
    this.text = first.card.text;
    this.icon = first.card.icon;
    this.resolveButton = false;
    this.enricherData = first.evidence;
    this.sourceWorkflow = first.card.sourceWorkflow;
    this.authoredByAutomation = true;
    this.members = members.map(({ card, evidence }) => ({
      card,
      label: evidence?.additional_info?.variant || card.text,
      severity: evidence?.additional_info?.severity,
    }));
    // The view the reader picked, kept on the card so it outlives a remount.
    this.activeVariant = '0';
    // Built once: the page asks for the content components on every render, and a
    // new function each time would be a new component type to React, remounting the
    // switch and dropping the reader's choice back to the first view.
    const ContentComponent = () => <GroupedEvidenceContent card={this} />;
    this.contentComponents = [ContentComponent];
  }

  async canRenderContent() {
    return this.members.length > 0;
  }

  // Every view's highlights, so a finding written on one view is never hidden
  // behind the switch.
  getHighLightsData = () => this.members.flatMap(({ card }) => card.getHighLightsData?.() || []);

  // The most severe of the views', which the page sorts by.
  severity = () =>
    this.members.reduce((best, { severity }) => ((SEVERITY_RANK[severity] || 0) > (SEVERITY_RANK[best] || 0) ? severity : best), undefined);

  getContentComponents = () => this.contentComponents;
}

function GroupedEvidenceContent({ card }) {
  const { members } = card;
  const [active, setActiveState] = useState(card.activeVariant);
  const setActive = (value) => {
    card.activeVariant = value;
    setActiveState(value);
  };
  const selected = members[Number(active)] || members[0];
  return (
    <Box>
      <Box sx={{ mb: 'var(--ds-space-3)' }}>
        <Toggle
          size='sm'
          options={members.map((member, index) => ({ value: String(index), label: member.label }))}
          activeValue={active}
          onChange={setActive}
        />
      </Box>
      {selected.card.getContentComponents().map((Component, index) => (
        <Component key={`${active}-${index}`} />
      ))}
    </Box>
  );
}

export default GroupedEvidenceCard;
