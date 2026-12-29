// Every string here is copied from the component that renders it, so a UI reword is one edit.

// /user-management boots slowly on dev and the tab lazy-loads CodeMirror, so cases get a wide budget.
export const SPEC_TIMEOUT_MS = 180000;
// The persistence case pays that boot three times: write, reload to prove it, then restore.
export const WRITE_TIMEOUT_MS = 540000;

export const RCA_FORMAT_PATH = "/user-management#ai-tools/rca-format";
export const AI_TOOLS_TAB_ID = "anchor-tab-AITools";
export const RCA_FORMAT_TAB_NAME = "Postmortem Format";
export const BUDGETS_LIMITS_TAB_NAME = "Budgets & Limits";
export const RCA_FORMAT_TAB_ELEMENT_ID = "rca-format";
export const BUDGETS_LIMITS_TAB_ELEMENT_ID = "budgets-limits";

export const EMPTY_STATE_TITLE = "Select an account";
export const EMPTY_STATE_DESCRIPTION = "Postmortem Format is configured per account — pick one above to view or edit its template.";

export const RCA_HEADER = "Postmortem Format";
export const RCA_SUBHEADER = "Customize the Markdown template used by AI to write the postmortem for your events (the Postmortem button on the Troubleshoot page).";
export const SAVE_BUTTON = "Save Changes";
export const SAVE_BUTTON_TESTID = "rca-format-save-btn";

export const TOAST_SAVED = "Postmortem format updated";
export const TOAST_SAVE_FAILED = "Failed to update Postmortem Format.";
export const TOAST_LOAD_FAILED = "Failed to load Postmortem Format.";
// What failOperation answers with; the tab shows the backend's own message when there is one.
export const SIMULATED_FAILURE = "Simulated backend failure";

export const ACCOUNT_SELECT_ID = "account-select";
export const ACCOUNT_PLACEHOLDER = "Select an account";
// The ellipsis is U+2026, not three dots.
export const OVERLAY_SEARCH_PLACEHOLDER = "Search…";
export const NO_RESULTS_TEXT = "No results found";

// Caps how many other accounts the search case checks, so a long account list stays one quick assertion.
export const MAX_SAMPLED_ACCOUNTS = 8;

export const TEMPLATE_PICKER_TESTID = "rca-format-template-picker";
export const TEMPLATE_PICKER_LABEL = "Start from template…";
export const DEFAULT_TEMPLATE_ITEM_ID = "rca-template-nudgebee-default";
export const NAMED_TEMPLATES = [
  {
    itemId: "rca-template-incident-postmortem",
    name: "Incident postmortem",
    description: "Timeline-heavy, with tracked action items and follow-ups.",
    firstLine: "# Postmortem: [Short title]",
  },
  {
    itemId: "rca-template-executive-summary",
    name: "Executive summary",
    description: "One page, impact and resolution first, minimal technical detail.",
    firstLine: "# Executive Incident Summary",
  },
  {
    itemId: "rca-template-itil-problem-record",
    name: "ITIL-style problem record",
    description: "Problem statement, known error, workaround, permanent fix.",
    firstLine: "# Problem Record (ITIL)",
  },
] as const;

export const REPLACE_DIALOG_TITLE = "Replace editor contents?";
export const REPLACE_CANCEL_TESTID = "rca-template-confirm-cancel";
export const REPLACE_LOAD_TESTID = "rca-template-confirm-load";

export const GET_RCA_FORMAT_OP = "GetRcaFormat";
export const UPDATE_RCA_FORMAT_OP = "UpdateRcaFormat";

export const CLUSTER_ACCOUNT = process.env.CLUSTER ?? "";
