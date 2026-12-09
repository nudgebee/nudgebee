// A number read off the screen, with how far it can be from the real value.
export interface Reading {
  value: number;
  tol: number;
}

const UNIT: Record<string, number> = { "": 1, K: 1e3, M: 1e6, B: 1e9 };

// "$1.35K" is anywhere in 1345..1355, so the tolerance is half of the last digit shown.
// "$0.1948" is exact to four decimals. Comparing with a flat cent would fail on the first
// and be loose on the second.
export function parseMoney(text: string): Reading {
  const match = text.match(/\$([\d,]*\.?\d+)\s*([KMB]?)/);
  if (!match) throw new Error(`Not a money value: "${text}"`);
  const digits = match[1].replace(/,/g, "");
  const unit = UNIT[match[2]];
  const decimals = (digits.split(".")[1] ?? "").length;
  return { value: Number(digits) * unit, tol: 0.5 * 10 ** -decimals * unit };
}

// "5,144" -> 5144, and the "of 11,089" at the end of a pager.
export function parseCount(text: string): number {
  const match = text.match(/[\d,]+(?!.*\d)/);
  if (!match) throw new Error(`Not a count: "${text}"`);
  return Number(match[0].replace(/,/g, ""));
}

// "6h 03m", "1m 04s", "3.4s", "32ms" -> seconds. Hours are shown with minutes only, so a value can be a minute short.
export function parseDuration(text: string): number {
  const parts = [...text.matchAll(/(\d+(?:\.\d+)?)(ms|h|m|s)/g)];
  if (parts.length === 0) throw new Error(`Not a duration: "${text}"`);
  const seconds: Record<string, number> = { ms: 0.001, s: 1, m: 60, h: 3600 };
  return parts.reduce((sum, [, amount, unit]) => sum + Number(amount) * seconds[unit], 0);
}
