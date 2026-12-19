/**
 * Shared colour palette. Charts use a soft **pastel** ramp (per design feedback)
 * so the surface reads calm and modern rather than neon. Order of preference:
 *   sky blue · sage green · lavender · blush · aqua · olive · mauve · slate.
 *
 * Canvas (Chart.js) can't read CSS vars, so chart series use the resolved hex
 * ramp from `seriesPalette()` (the shared --ds-chart-* ramp); chips keep the DS
 * token-based `MODEL_HUE`.
 */
import { seriesPalette } from '@shared/charts/chartPlugins';

/** hex (#rrggbb) → rgba string with the given alpha. For chart fills/gradients. */
export function withAlpha(hex: string, alpha: number): string {
  const h = hex.replace('#', '');
  const r = parseInt(h.slice(0, 2), 16);
  const g = parseInt(h.slice(2, 4), 16);
  const b = parseInt(h.slice(4, 6), 16);
  return `rgba(${r}, ${g}, ${b}, ${alpha})`;
}

const MODEL_ORDER = ['claude-opus-4', 'claude-haiku-4', 'gpt-4o', 'gemini-2.5-pro', 'titan-text-bedrock', 'llama-3-70b-self'];

// Live ramp (brand --ds-chart-*), so a branded palette reaches these charts too.
const liveColor = (key: string, index: number): string => {
  const palette = seriesPalette();
  const slot = MODEL_ORDER.indexOf(key);
  return palette[(slot >= 0 ? slot : index) % palette.length];
};

export function modelColor(model: string, index = 0): string {
  return liveColor(model, index);
}

export function seriesColor(key: string, index: number): string {
  return liveColor(key, index);
}

/** Categorical chip hue per model — DS token families (used by Chip, not canvas). */
export const MODEL_HUE: Record<string, 'violet' | 'blue' | 'green' | 'teal' | 'amber' | 'slate'> = {
  'claude-opus-4': 'blue',
  'claude-haiku-4': 'green',
  'gpt-4o': 'violet',
  'gemini-2.5-pro': 'teal',
  'titan-text-bedrock': 'amber',
  'llama-3-70b-self': 'slate',
};
