import { Page, Locator } from "@playwright/test";
import { CommonLocators } from "../GlobalLocators";

export class WorkflowLocators extends CommonLocators {
  readonly autoPilotSidenavBtn: Locator;
  readonly createdByFilter: Locator;
  readonly filterSearchInput: Locator;
  readonly rowDeleteMenuItem: Locator;
  readonly createAutomationBtn: Locator;
  readonly createNewAutomationModal: Locator;
  readonly createAccountSelect: Locator;
  readonly makeAnAutomationCard: Locator;

  readonly editTitleBtn: Locator;
  readonly titleInput: Locator;
  readonly confirmTitleBtn: Locator;
  readonly manualTriggerOption: Locator;
  readonly scheduleTriggerOption: Locator;
  readonly webhookTriggerOption: Locator;
  readonly eventTriggerOption: Locator;
  readonly jsonPanelToggleBtn: Locator;
  readonly codeMirrorEditor: Locator;
  readonly applyJsonBtn: Locator;
  readonly saveBtn: Locator;
  readonly runBtn: Locator;
  readonly triggerAutomationBtn: Locator;
  readonly statusDropdown: Locator;
  readonly activeStatusOption: Locator;
  readonly backBtn: Locator;
  readonly nameSearchInput: Locator;
  readonly deleteConfirmBtn: Locator;

  readonly action_tickets_create: Locator;
  readonly action_tickets_get: Locator;
  readonly action_tickets_resolve: Locator;
  readonly action_tickets_add_comment: Locator;
  readonly action_tickets_get_comments: Locator;
  readonly action_tickets_transition: Locator;
  readonly action_tickets_update: Locator;
  readonly action_tickets_assign: Locator;
  readonly action_notifications_im: Locator;
  readonly action_notifications_email: Locator;
  readonly action_llm_nubi: Locator;
  readonly action_llm_mcp_call: Locator;
  readonly action_llm_investigate: Locator;
  readonly action_llm_summary: Locator;
  readonly action_k8s_cli: Locator;
  readonly select_channel: Locator;
  readonly select_team: Locator;

  readonly dialog: Locator;
  readonly dialogContent: Locator;
  readonly integrationIdDropdown: Locator;
  readonly projectKeyDropdown: Locator;
  readonly assigneeDropdown: Locator;
  readonly assigneeSearchInput: Locator;
  readonly assigneeOptions: Locator;
  readonly account_id_input: Locator;
  readonly project_id_input: Locator;
  readonly ticket_id_input: Locator;
  readonly project_key_input: Locator;
  readonly Integration_Id_github: Locator;
  readonly project_key_input_github: Locator;
  readonly integration_id_input: Locator;
  readonly actionPanelCloseBtn: Locator;

  readonly dryRunBtn: Locator;
  readonly runTaskBtn: Locator;
  readonly actionTestResultChip: Locator;

  constructor(page: Page) {
    super(page);

    this.autoPilotSidenavBtn = page.locator("#auto-pilot-sidenavbutton");
    // Created By renders only for tenant-level roles, after the session roles load.
    this.createdByFilter = page
      .locator("#auto-complete-workflow-filter-created-by")
      .or(page.locator("#workflow-listing-box").getByRole("button", { name: /^Created By/ }))
      .first();
    // FilterDropdown portals its search box into a Popover, so it is page-scoped.
    this.filterSearchInput = page.locator(".MuiPopover-root").getByPlaceholder(/^Search/).first();
    // MUI menu items carry nested spans, so getByRole("menuitem", { name }) matches nothing here.
    this.rowDeleteMenuItem = page.locator('[role="menuitem"]:visible', { hasText: "Delete" }).first();
    this.createAutomationBtn = page.locator("#workflow-listing-create-btn");
    this.createNewAutomationModal = page.getByText("Create a New Automation", { exact: true });
    this.createAccountSelect = page.locator("#wf-create-account-select");
    this.makeAnAutomationCard = page.getByText("Make an Automation", { exact: true });

    this.editTitleBtn = page.getByRole('button', { name: 'Edit title' }).first();
    this.titleInput = page.locator(".MuiOutlinedInput-input").first();
    this.confirmTitleBtn = page.locator('button:has([data-testid="CheckIcon"])').first();
    this.manualTriggerOption = page.getByTestId("trigger-option-manual");
    this.scheduleTriggerOption = page.getByTestId("trigger-option-schedule");
    this.webhookTriggerOption = page.getByTestId("trigger-option-webhook");
    this.eventTriggerOption = page.getByTestId("trigger-option-event");
    this.jsonPanelToggleBtn = page.getByText("JSON", { exact: true }).locator("..");
    this.codeMirrorEditor = page.locator(".cm-content");
    this.applyJsonBtn = page.getByRole("button", { name: "Apply" });
    this.saveBtn = page.locator("#workflow-save-btn");
    this.runBtn = page.locator("#run-current-btn");
    this.triggerAutomationBtn = page.getByRole("button", { name: "Trigger Automation" });
    this.backBtn = page.locator("#workflow-back-btn");
    this.nameSearchInput = page.locator("#workflow-name-search");
    this.deleteConfirmBtn = page.locator("#workflow-delete-confirm-btn");
    this.statusDropdown = page
      .locator(".MuiAutocomplete-root")
      .filter({ hasNot: page.locator("#auto-complete-global-cluster") })
      .last();
    this.activeStatusOption = page.getByRole("option", { name: "ACTIVE", exact: true });

    this.action_tickets_create = page.getByTestId("rf__node-tickets_create");
    this.action_tickets_get = page.getByTestId("rf__node-tickets_get");
    this.action_tickets_resolve = page.getByTestId("rf__node-tickets_resolve");
    this.action_tickets_add_comment = page.getByTestId("rf__node-tickets_add_comment");
    this.action_tickets_get_comments = page.getByTestId("rf__node-tickets_get_comments");
    this.action_tickets_transition = page.getByTestId("rf__node-tickets_transition");
    this.action_tickets_update = page.getByTestId("rf__node-tickets_update");
    this.action_tickets_assign = page.getByTestId("rf__node-tickets_assign");
    this.action_notifications_im = page.getByTestId("rf__node-notifications_im");
    this.action_notifications_email = page.getByTestId("rf__node-notifications_email");
    this.action_llm_nubi = page.getByTestId("rf__node-llm_nubi");
    this.action_llm_mcp_call = page.getByTestId("rf__node-llm_mcp_call");
    this.action_llm_investigate = page.getByTestId("rf__node-llm_investigate");
    this.action_llm_summary = page.getByTestId("rf__node-llm_summary");
    this.action_k8s_cli = page.getByTestId("rf__node-k8s_cli");
    this.select_channel = page.locator("#auto-complete-channel");
    this.select_team = page.locator("#auto-complete-team-id");

    this.dialog = page.locator("div.MuiDialog-container");
    this.dialogContent = page.locator("div.MuiDialog-container .MuiDialogContent-root");
    this.integrationIdDropdown = page.locator("div.MuiDialog-container #auto-complete-integration-id");
    // The design-system select renders button#project_key; the older combobox keeps #auto-complete-project-key.
    this.projectKeyDropdown = page.locator("div.MuiDialog-container #project_key, div.MuiDialog-container #auto-complete-project-key").first();
    this.assigneeDropdown = page
      .locator('div.MuiDialog-container [data-testid="options-source-assignee"]')
      .getByRole("button")
      .or(page.locator("div.MuiDialog-container #auto-complete-assignee"))
      .first();
    // the options popup portals outside the dialog, so the page-level match is the working fallback
    this.assigneeSearchInput = page
      .locator("div.MuiDialog-container")
      .getByPlaceholder("Search or type assignee...")
      .or(page.getByPlaceholder("Search or type assignee..."))
      .first();
    this.assigneeOptions = page.locator('[role="option"]');
    this.account_id_input = page.locator("div.MuiDialog-container").getByRole("combobox").first();
    this.project_id_input = page.getByPlaceholder("Select project");
    this.ticket_id_input = page.getByRole("textbox", { name: "Ticket ID to retrieve" });
    this.project_key_input = page.getByRole("textbox", { name: "Project key (required for GitHub/GitLab in owner/repo format)" });
    this.Integration_Id_github = page.locator("div.MuiDialog-container").getByPlaceholder("Ticket integration to use");
    this.project_key_input_github = page.locator("div.MuiDialog-container").getByPlaceholder("Project key (required for GitHub/GitLab in owner/repo format)");
    this.integration_id_input = page.locator("#auto-complete-field-for-label").nth(1);
    this.actionPanelCloseBtn = page.locator('div.MuiDialog-container [data-testid="CloseIcon"]').first();

    this.dryRunBtn = page.locator("div.MuiDialog-container").getByRole("button", { name: "Dry Run" });
    this.runTaskBtn = page.locator("div.MuiDialog-container").getByRole("button", { name: "Run Task" });
    this.actionTestResultChip = page.locator("div.MuiDialog-container .MuiChip-label");
  }

  // getByRole name matching misses this option (nested span), so the hasText form is the fallback.
  filterOption(label: string): Locator {
    return this.page
      .getByRole("option", { name: label, exact: true })
      .or(this.page.locator('[role="option"]').filter({ hasText: label }))
      .first();
  }

  // Row menu ids carry the automation uuid; the prefix match covers a link whose href had no id.
  rowMenuBtn(workflowId?: string): Locator {
    return workflowId ? this.page.locator(`#workflow-menu-${workflowId}`) : this.page.locator('[id^="workflow-menu-"]').first();
  }

  getSuccessMessage(workflowName: string): Locator {
    return this.page.getByText(`Automation "${workflowName}" created successfully`);
  }
}
