
// Shared literals for the Admin -> AI & Tools -> Tools & MCP suite. Every string
// here is copied from the component that renders it, so a UI reword is one edit.

// Per-test budget. /user-management boots slowly on dev — the tab body only
// mounts after the session resolves, and ListTools then fetches the tool
// catalogue before it paints. Matches the budget tests/admin/UsageLimits and
// tests/admin/TenantSettings already run with.
export const SPEC_TIMEOUT_MS = 180000;

// app/src/pages/user-management/index.jsx — the AI & Tools entry sets id:'AITools'
// and fragment:'ai-tools', and app/src/components/llm/admin/aiToolsConfig.js gives
// this sub-tab the 'tools-mcp' fragment. AnchorComponent routes '#<parent>/<child>'.
export const TOOLS_MCP_PATH = "/user-management#ai-tools/tools-mcp";
export const AI_TOOLS_TAB_ID = "anchor-tab-AITools";
export const TOOLS_MCP_TAB_NAME = "Tools & MCP";

// The sub-tab's own id, from AI_TOOLS_SUB_TABS. Tabs.jsx passes it through
// a11yProps(opt.value, opt.id), which prefers the option's id over the positional
// `tab-${index}` — so this survives a feature flag dropping a sibling sub-tab.
export const TOOLS_MCP_TAB_FRAGMENT = "tools-mcp";

// ToolsAndMCPAdminTab.jsx renders these two as a single-selection ToggleGroup
// whose ariaLabel repeats the tab name.
export const TOGGLE_GROUP_NAME = "Tools & MCP";
export const TOGGLE_TOOLS = "Tools";
export const TOGGLE_MCP = "MCP Servers";

// ListingLayout / CustomTable ids from ListTools.jsx and MCPConfigList.jsx.
// CustomTable derives its body id as `${id}-body` and its empty-state heading id
// as `${id}-no-data` (EmptyData.jsx), which is the one stable handle either
// listing gives us for "the fetch landed and returned nothing".
export const TOOLS_LISTING_ID = "all-tools";
export const TOOLS_TABLE_BODY_ID = "tools-body";
export const TOOLS_EMPTY_ID = "tools-no-data";
export const MCP_LISTING_ID = "mcp-config-list";
export const MCP_TABLE_BODY_ID = "mcp-config-body";
export const MCP_EMPTY_ID = "mcp-config-no-data";

// ListTools.jsx toolbar control ids. SearchInput renders <input id={id}> and
// FilterDropdown renders its trigger as <button id={`auto-complete-${id}`}>.
export const TOOL_SEARCH_ID = "tool-search";
export const TOOL_SEARCH_PLACEHOLDER = "Search Tool";
export const CREATED_BY_FILTER_ID = "auto-complete-tool-created-by-filter";
export const STATUS_FILTER_ID = "auto-complete-tool-status-filter";

// MCPConfigList.jsx toolbar control id.
export const MCP_STATUS_FILTER_ID = "auto-complete-mcp-config-status-filter";

// CREATED_BY_OPTIONS in ListTools.jsx — a fixed pair, not derived from data.
export const CREATED_BY_SYSTEM = "System Generated";
export const CREATED_BY_USER = "User Created";

// STATUS_OPTIONS in MCPConfigList.jsx. The Tools status filter is derived from
// whatever statuses the loaded tools carry, so its options are read at runtime
// rather than pinned here.
export const MCP_STATUS_ENABLED = "Enabled";
export const MCP_STATUS_DISABLED = "Disabled";

// OwnerTypeBadge.jsx renders `${brandTitle} System` for a system tool and the
// fixed userLabel for a custom one. Only the custom label is a constant — the
// system half interpolates the tenant's branding title, so it is matched by the
// word "System" instead of being pinned.
// Both are matched case-insensitively, and that is load-bearing rather than
// defensive: the badge carries `text-transform: uppercase`, and innerText()
// applies CSS transforms, so the cell really reads "USER CREATED".
export const BADGE_USER_CREATED = /user created/i;
export const BADGE_SYSTEM_WORD = /system/i;

// Column headers ListTools.jsx renders. The tenant-wide read (no account picked)
// swaps NB Tool Type + Actions for a single Account column, which is what makes
// these two sets the proof that the account filter actually changed the mount.
export const HEADER_NAME = "Name";
export const HEADER_DESCRIPTION = "Description";
export const HEADER_STATUS = "Status";
export const HEADER_ACCOUNT = "Account";
export const HEADER_NB_TOOL_TYPE = "NB Tool Type";
export const HEADER_ACTIONS = "Actions";

// MCPConfigList.jsx HEADERS.
export const MCP_HEADER_CONNECTION = "Connection";
export const MCP_HEADER_CREATED_BY = "Created By";

// The read-only Banner ToolsAndMCPAdminTab.jsx renders over the MCP sub-view.
// ds/Banner gives an 'info' tone role="status".
// Either wording: dev runs main's app until this banner change is deployed,
// while the suite runs the branch's specs (#40399). Drop the old wording then.
export const MCP_BANNER_TEXT = /This view is read-only\.|Choose which tools need approval here/;
export const MCP_BANNER_ACTION = "Manage in Integrations";

// AdminAccountFilter -> AccountSelect passes id='account-select' and, without
// `required`, shows "All accounts" as the empty filter's placeholder (not an option).
export const ACCOUNT_SELECT_ID = "account-select";
export const ALL_ACCOUNTS_LABEL = "All accounts";

// How long the MCP listing gets to finish a server-side refetch and settle on a
// consistent row set. Longer than the client-side budget below because it covers
// a real round trip, and paid only on the failure path — the success path
// resolves on the first retry.
export const MCP_REFETCH_TIMEOUT_MS = 60000;

// How long the tools table gets to repaint after a client-side filter change.
// The filter is a useEffect over already-loaded rows, so this only has to cover
// a React commit, not a fetch.
export const FILTER_SETTLE_MS = 20000;
