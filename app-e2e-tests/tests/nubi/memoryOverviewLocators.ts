// Not for OSS
import { Locator, Page } from "@playwright/test";
import { CommonLocators } from "../GlobalLocators";

export type SeeAllKind = "decisions" | "sessions" | "collective";

const SEE_ALL_LABEL: Record<SeeAllKind, RegExp> = {
  decisions: /^See (the decision|all \d+ decisions)$/,
  sessions: /^See all past chats$/,
  collective: /^See (the team knowledge entry|all \d+ team knowledge entries)$/,
};

export function memoryTab(page: Page, name: string): Locator {
  return page.getByRole("tab", { name, exact: true });
}

// b-Cortex > Memory > Memories under MEMORY_UI_V2 (MemoryOverviewTab.jsx); row xpaths are fallbacks for builds without the memory-row testids.
export class MemoryOverviewLocators extends CommonLocators {
  readonly memoriesTab: Locator;
  readonly soulTab: Locator;
  readonly privacyTab: Locator;
  readonly patternsTab: Locator;
  readonly bCortexDialog: Locator;
  readonly closeDialogBtn: Locator;
  readonly bCortexDisabledPanel: Locator;
  readonly overview: Locator;
  readonly personalHeader: Locator;
  readonly personalDescription: Locator;
  readonly searchInput: Locator;
  readonly relevantSection: Locator;
  readonly filterGroup: Locator;
  readonly filterChips: Locator;
  readonly allChip: Locator;
  readonly habitChip: Locator;
  readonly guessChip: Locator;
  readonly rowTags: Locator;
  readonly rows: Locator;
  readonly habitRows: Locator;
  readonly guessRows: Locator;
  readonly keptPrefRows: Locator;
  readonly noMatchMessage: Locator;
  readonly nothingHereMessage: Locator;
  readonly showAllBtn: Locator;
  readonly showFewerBtn: Locator;
  readonly keepBtns: Locator;
  readonly forgetBtns: Locator;
  readonly reviewCard: Locator;
  readonly reviewCardNote: Locator;
  readonly guessFreshnessLine: Locator;
  readonly editDialog: Locator;
  readonly editTextarea: Locator;
  readonly editSaveBtn: Locator;
  readonly editCancelBtn: Locator;
  readonly keptToast: Locator;
  readonly typedForm: Locator;
  readonly typedSaveBtn: Locator;
  readonly typedResetBtn: Locator;
  readonly memoryScopeToggle: Locator;

  constructor(page: Page) {
    super(page);

    this.memoriesTab = memoryTab(page, "Memories");
    this.soulTab = memoryTab(page, "Soul");
    this.privacyTab = memoryTab(page, "Privacy");
    this.patternsTab = memoryTab(page, "Patterns");

    // Attribute match, not getByRole: MUI aria-hides b-Cortex while the stacked Edit memory modal is up.
    this.bCortexDialog = page.locator('[role="dialog"]').filter({ hasText: "b-Cortex" }).first();
    this.closeDialogBtn = this.bCortexDialog
      .getByRole("button", { name: "Close", exact: true })
      .or(this.bCortexDialog.locator("#close-modal-btn"))
      .first();
    this.bCortexDisabledPanel = this.bCortexDialog.getByText("b-Cortex not enabled for your tenant", { exact: true }).first();

    this.overview = page.getByTestId("memory-overview");
    // Branded copy, so only the brand-free parts are matched.
    this.personalHeader = this.overview.getByText(/^What .+ remembers about you$/).first();
    this.personalDescription = this.overview.getByText(/looks up when a question needs it\. Your style and settings are in Soul\.$/).first();
    // SearchInput passes its label as the placeholder only.
    this.searchInput = this.overview.getByPlaceholder("Search your memory", { exact: true });

    this.relevantSection = this.overview
      .getByRole("region", { name: "Looked up when relevant", exact: true })
      .or(this.overview.locator('section[aria-label="Looked up when relevant"]'))
      .first();
    this.filterGroup = this.relevantSection
      .getByRole("group", { name: "Filter by source", exact: true })
      .or(this.relevantSection.locator('fieldset[aria-label="Filter by source"]'))
      .first();
    this.filterChips = this.filterGroup.getByRole("button");
    this.allChip = this.filterChip("All");
    this.habitChip = this.filterChip("Your habit");
    this.guessChip = this.filterGroup.getByRole("button", { name: /^.+ guessed \d+$/ });

    this.rowTags = this.relevantSection.locator('[data-variant="tag"]');
    // Fallback walks tag chip -> meta box -> content box -> row.
    this.rows = this.relevantSection.getByTestId("memory-row").or(this.rowTags.locator("xpath=ancestor::div[3]"));
    this.habitRows = this.rowsOfKind(/^Your habit$/);
    this.guessRows = this.rowsOfKind(/^.+ guessed$/);
    this.keptPrefRows = this.rowsOfKind(/^You kept$/);

    this.noMatchMessage = this.relevantSection.getByText("Nothing matches your search.", { exact: true });
    this.nothingHereMessage = this.relevantSection.getByText("Nothing here yet.", { exact: true });
    this.showAllBtn = this.relevantSection.getByRole("button", { name: /^Show all \d+$/ });
    this.showFewerBtn = this.relevantSection.getByRole("button", { name: "Show fewer", exact: true });
    this.keepBtns = this.relevantSection.getByRole("button", { name: "Keep", exact: true });
    this.forgetBtns = this.relevantSection.getByRole("button", { name: "Forget", exact: true });

    // ds/Card interactive renders role=button named by its whole text.
    this.reviewCard = this.overview.getByRole("button").filter({ hasText: "Needs your review" }).first();
    this.reviewCardNote = this.reviewCard.getByText(/^.+'s guesses that will expire$/);
    this.guessFreshnessLine = this.overview.getByText(/ guessed — stops being used after 30 days without use\. Keep makes it permanent\.$/).first();

    this.editDialog = page.locator('[role="dialog"]').filter({ hasText: "Edit memory" }).first();
    this.editTextarea = this.editDialog
      .getByRole("textbox", { name: /^What should .+ remember\?$/ })
      .or(this.editDialog.locator("textarea:visible"))
      .first();
    this.editSaveBtn = this.editDialog.getByRole("button", { name: "Save", exact: true });
    this.editCancelBtn = this.editDialog.getByRole("button", { name: "Cancel", exact: true });

    // Toast root is aria-hidden while b-Cortex is open, so it is matched by attribute.
    this.keptToast = page
      .locator('[aria-label="Notifications"]')
      .getByText(/^Kept\. .+ will keep using it\.$/)
      .or(page.locator('[role="status"], [role="alert"]').filter({ hasText: /^Kept\. .+ will keep using it\.$/ }))
      .first();

    // v2 Soul stacks the Typed preferences form under SoulTab; sibling rung covers builds without the testid.
    this.typedForm = this.bCortexDialog.getByTestId("preferences-tab").or(this.bCortexDialog.locator('[data-testid="soul-tab"] + div')).first();
    this.typedSaveBtn = this.typedForm.getByRole("button", { name: "Save", exact: true });
    this.typedResetBtn = this.typedForm.getByRole("button", { name: "Reset", exact: true });
    this.memoryScopeToggle = this.bCortexDialog.getByRole("group", { name: "Memory scope" });
  }

  // Source chips read "<label> <count>".
  filterChip(label: string): Locator {
    return this.filterGroup.getByRole("button", { name: new RegExp(`^${escapeRegex(label)} \\d+$`) });
  }

  // A chip whose whole name is known, count included.
  filterChipNamed(name: string): Locator {
    return this.filterGroup.getByRole("button", { name, exact: true });
  }

  overviewText(text: string): Locator {
    return this.overview.getByText(text);
  }

  scopeOption(label: string): Locator {
    return this.overview.getByRole("group", { name: "Whose memory" }).getByRole("radio", { name: label });
  }

  seeAllBtn(kind: SeeAllKind): Locator {
    return this.overview.getByRole("button", { name: SEE_ALL_LABEL[kind] }).first();
  }

  // Matched on the ds/Modal title, not hasText: the b-Cortex overview behind it also renders these words.
  seeAllModal(title: string): Locator {
    return this.page.locator('[role="dialog"]').filter({ has: this.page.locator("#alert-dialog-title").getByText(title, { exact: true }) });
  }

  rowsOfKind(tag: RegExp): Locator {
    return this.rows.filter({ has: this.page.locator('[data-variant="tag"]').filter({ hasText: tag }) });
  }

  // Fallback: the row's own text is the first <p> of its content box.
  rowText(row: Locator): Locator {
    return row.getByTestId("memory-row-text").or(row.locator("xpath=./div[1]/p[1]")).first();
  }

  rowWithText(text: string): Locator {
    const needle = exactText(text);
    const textCell = this.page.getByTestId("memory-row-text").filter({ hasText: needle }).or(this.page.locator("xpath=./div[1]/p[1]").filter({ hasText: needle }));
    return this.rows.filter({ has: textCell }).first();
  }

  // The count is the first line of a summary card; the card renders no testid or role for it.
  cardCount(card: Locator): Locator {
    return card.locator("p").first();
  }

  rowTag(row: Locator): Locator {
    return row.locator('[data-variant="tag"]');
  }

  keepIn(row: Locator): Locator {
    return row.getByRole("button", { name: "Keep", exact: true });
  }

  editIn(row: Locator): Locator {
    return row.getByRole("button", { name: "Edit", exact: true });
  }

  forgetIn(row: Locator): Locator {
    return row.getByRole("button", { name: "Forget", exact: true });
  }

  // The meta caption ("Seen 2d ago · Kept") sits beside the tag chip.
  rowCaption(row: Locator): Locator {
    return row.getByTestId("memory-row-caption").or(row.locator("xpath=./div[1]/div[last()]/p[1]")).first();
  }
}

function escapeRegex(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

// hasText does not normalise whitespace for a RegExp, hence the \s* padding.
export function exactText(value: string): RegExp {
  return new RegExp(`^\\s*${escapeRegex(value)}\\s*$`);
}
