// Dispatch keys api-server stamps on evidence an automation wrote
// (api-server/services/event/authored_evidence.go). html cards get their own key
// so a page build from before them matches nothing and shows no card, instead of
// drawing untrusted markup through the markdown card.
export const AUTHORED_EVIDENCE_RENDERER = 'workflow_evidence';
export const AUTHORED_HTML_EVIDENCE_RENDERER = 'workflow_evidence_html';

// True for every card an automation wrote, whichever key it carries. The card
// header uses it to say an automation added the card.
export const isAuthoredEvidence = (evidence) => {
  const actionName = evidence?.additional_info?.actual_action_name;
  return actionName === AUTHORED_EVIDENCE_RENDERER || actionName === AUTHORED_HTML_EVIDENCE_RENDERER;
};
