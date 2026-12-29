import { Page, test } from "@playwright/test";

export type AccountProvider = "AWS" | "Azure" | "GCP" | "SelfHosted";

export interface ResolvedAccount {
  id: string;
  name: string;
  provider: AccountProvider;
  matchedBy: "exact" | "case-insensitive" | "contains" | "closest" | "first";
}

interface AccountRow {
  id: string;
  account_name: string;
  cloud_provider: string;
}

// Same query and active-only filter the header account dropdown uses (app/src/api1/home GET_CLOUD_ACCOUNTS).
const GET_CLOUD_ACCOUNTS = `query GetCloudAccounts { cloud_accounts: accounts_list(where: {status: {_eq: "active"}}) { rows { id account_name cloud_provider } } }`;

// One lookup per worker per env + provider + wanted name.
const resolved = new Map<string, ResolvedAccount | null>();

const tokens = (text: string): string[] => text.toLowerCase().split(/[^a-z0-9]+/).filter((t) => t.length >= 3);

export function pickAccount(rows: AccountRow[], provider: AccountProvider, wanted: string | undefined): ResolvedAccount | null {
  // Server order kept: it is the order the app itself falls back on (first account).
  const candidates = rows.filter((r) => r.cloud_provider?.toLowerCase() === provider.toLowerCase());
  if (!candidates.length) return null;

  // An account row can arrive without a name, so every read of it goes through this.
  const nameOf = (row: AccountRow): string => row.account_name || "";
  const as = (row: AccountRow, matchedBy: ResolvedAccount["matchedBy"]): ResolvedAccount => ({ id: row.id, name: nameOf(row), provider, matchedBy });
  const want = (wanted ?? "").trim();
  if (want) {
    const lower = want.toLowerCase();
    const exact = candidates.find((r) => nameOf(r) === want);
    if (exact) return as(exact, "exact");
    const ci = candidates.find((r) => nameOf(r).toLowerCase() === lower);
    if (ci) return as(ci, "case-insensitive");
    // An empty name would be contained in every wanted name, so it never counts as a match here.
    const contains = candidates.find((r) => {
      const name = nameOf(r).toLowerCase();
      return name !== "" && (name.includes(lower) || lower.includes(name));
    });
    if (contains) return as(contains, "contains");
    const wantTokens = tokens(want);
    const scored = candidates
      .map((r) => ({ r, score: tokens(nameOf(r)).filter((t) => wantTokens.includes(t)).length }))
      .filter((s) => s.score > 0)
      .sort((a, b) => b.score - a.score);
    if (scored.length) return as(scored[0].r, "closest");
  }
  return as(candidates[0], "first");
}

// Finds the account for `provider`: the env name when it still exists, else the closest active one of that provider.
export async function resolveCloudAccount(page: Page, provider: AccountProvider, wanted: string | undefined): Promise<ResolvedAccount | null> {
  const key = `${process.env.BASE_URL}|${provider}|${wanted ?? ""}`;
  if (!resolved.has(key)) resolved.set(key, pickAccount(await fetchActiveAccounts(page), provider, wanted));
  const account = resolved.get(key) ?? null;
  if (account && wanted && account.matchedBy !== "exact") {
    const note = `${provider} account '${wanted}' not found exactly; using '${account.name}' (matched by ${account.matchedBy}). Update the env file so the run targets the intended account.`;
    console.warn(`[cloudAccountResolver] ${note}`);
    test.info().annotations.push({ type: "warning", description: note });
  }
  return account;
}

async function fetchActiveAccounts(page: Page): Promise<AccountRow[]> {
  const res = await page.request.post("/api/graphql", {
    data: { query: GET_CLOUD_ACCOUNTS, operationName: "GetCloudAccounts", variables: {} },
    headers: { "Content-Type": "application/json" },
    failOnStatusCode: false,
    timeout: 30000,
  });
  const body = await res.json().catch(() => null);
  const rows: AccountRow[] | undefined = body?.data?.cloud_accounts?.rows;
  if (!Array.isArray(rows)) {
    throw new Error(`GetCloudAccounts returned no rows (HTTP ${res.status()}): ${JSON.stringify(body?.errors ?? body).slice(0, 300)}`);
  }
  return rows;
}
