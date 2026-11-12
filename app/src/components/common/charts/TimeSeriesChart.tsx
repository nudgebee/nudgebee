/**
 * TimeSeriesChart — a generic multi-series time chart (stacked bar / stacked
 * area / multi-line) with a per-series totals legend, drawn through the shared
 * `BarChart` / `SeriesChart` primitives.
 *
 * It owns the cross-cutting "series chart" composition that features used to
 * re-roll: building gradient datasets from `{ labels, series }`, the white
 * tabular tooltip + base options, the on-bar stacked totals + average line (bar)
 * or end-of-line value labels (line/area), and the legend with per-series totals.
 *
 * Everything feature-specific is injected — `format`/`compactFormat` for value
 * display and `colorFor` for the palette — so it stays decoupled from any one
 * domain's data types or formatters.
 *
 * Don't: pass already-built Chart.js datasets here — use `BarChart`/`SeriesChart`
 * (`Chart.Bar` / `Chart.Series`) directly for that. This component is for the
 * `{ labels, series }` shape plus the totals legend.
 */
import * as React from 'react';
import { Box } from '@mui/material';
import BarChart from './BarChart';
import SeriesChart from './SeriesChart';
import { averageLine, baseChartOptions, stackedTotalLabels, withAlpha, seriesPalette, type YTickFormat } from './chartPlugins';
import { compactCurrency } from './externalTooltip';

export interface SeriesDatum {
  key: string;
  data: number[];
}

export type TimeSeriesShape = 'bar' | 'area' | 'line';

export interface TimeSeriesChartProps {
  labels: string[];
  series: SeriesDatum[];
  /** Bar (stacked, default) · area (stacked fills) · line (multi-line). */
  shape?: TimeSeriesShape;
  /** Full value formatter — tooltip, legend totals, line end-labels. Default: rounded integer. */
  format?: (value: number) => string;
  /** Compact formatter — y-axis ticks, on-bar totals, average line. Default: compactCurrency. */
  compactFormat?: (value: number) => string;
  /** Legend-total formatter; the full `format` value moves to a hover title. Default: `format`. */
  legendFormat?: (value: number) => string;
  /** Integer y-axis (e.g. call counts): whole-number tick steps; labels use `compactFormat` when given. */
  integerY?: boolean;
  /** Colour per series key. Default: built-in categorical ramp by index. */
  colorFor?: (key: string, index: number) => string;
  /** Render the per-series totals legend below the chart (default true). */
  showLegend?: boolean;
  height?: number;
  id?: string;
  /** Click a column/point to drill; receives its label + index. */
  onSelectPoint?: (label: string, index: number) => void;
  /** Series keys drawn as thin dotted reference lines (thresholds), without a fill. */
  referenceKeys?: string[];
  /** Legend value: the series total (default) or its latest value — a level metric's samples do not sum. */
  legendValue?: 'total' | 'last';
}

/** Top→bottom gradient per bar (full colour → lighter) for depth. */
function barGradient(color: string) {
  return (context: { chart: { ctx: CanvasRenderingContext2D; chartArea?: { top: number; bottom: number } } }) => {
    const { ctx, chartArea } = context.chart;
    if (!chartArea) return color;
    const g = ctx.createLinearGradient(0, chartArea.top, 0, chartArea.bottom);
    g.addColorStop(0, color);
    g.addColorStop(1, withAlpha(color, 0.6));
    return g;
  };
}

/** Soft top→bottom area fill under a line; falls back to a flat tint pre-layout. */
function areaFill(color: string, strong: boolean) {
  const topA = strong ? 0.42 : 0.3;
  return (context: { chart: { ctx: CanvasRenderingContext2D; chartArea?: { top: number; bottom: number } } }) => {
    const { ctx, chartArea } = context.chart;
    if (!chartArea) return withAlpha(color, 0.12);
    const g = ctx.createLinearGradient(0, chartArea.top, 0, chartArea.bottom);
    g.addColorStop(0, withAlpha(color, topA));
    g.addColorStop(1, withAlpha(color, 0.02));
    return g;
  };
}

/** Module-level so these defaults keep one identity across renders — inline
 *  defaults would be new functions each render and defeat the memos keyed on
 *  them (`datasets` on colorFor, `endLabels` on format). */
const paletteColorFor = (_key: string, index: number) => {
  const palette = seriesPalette();
  return palette[index % palette.length];
};
const roundedFormat = (value: number) => String(Math.round(value));

export function TimeSeriesChart({
  labels,
  series,
  shape = 'bar',
  format = roundedFormat,
  compactFormat: compactFormatProp,
  legendFormat,
  integerY = false,
  colorFor = paletteColorFor,
  showLegend = true,
  height = 264,
  id,
  onSelectPoint,
  referenceKeys,
  legendValue = 'total',
}: TimeSeriesChartProps) {
  const isBar = shape === 'bar';
  const isArea = shape === 'area';
  const stacked = isBar || isArea;

  // The default palette comes from the brand's --ds-chart-* tokens; keying on it
  // repaints a chart drawn before the brand applied.
  const paletteKey = colorFor === paletteColorFor ? seriesPalette().join(',') : '';
  const datasets = React.useMemo(
    () =>
      series.map(({ key, data }, i) => {
        const color = colorFor(key, i);
        if (isBar) {
          return {
            label: key,
            data: data.map((v) => Number((v ?? 0).toFixed(2))),
            backgroundColor: barGradient(color),
            borderColor: withAlpha(color, 0.9),
            borderWidth: { top: 1, right: 0, bottom: 0, left: 0 },
            borderRadius: 3,
            maxBarThickness: 40,
          };
        }
        // line / area: a single line reads richer with a fill; many thin strokes
        // keep subtle gradient fills so they layer without mud. `area` forces fills.
        // Reference lines are strokes only.
        const reference = Boolean(referenceKeys?.includes(key));
        const fill = !reference && (isArea || series.length <= 3);
        return {
          label: key,
          data,
          borderColor: color,
          backgroundColor: fill ? areaFill(color, isArea) : color,
          fill: isArea && !reference ? (i === 0 ? 'origin' : '-1') : fill ? 'origin' : false,
          borderWidth: reference || isArea ? 1.5 : 2.5,
          ...(reference ? { borderDash: [2, 3] } : {}),
          pointRadius: 0,
          pointHoverRadius: 4,
          pointBackgroundColor: color,
          tension: 0.35,
        };
      }),
    [series, colorFor, isBar, isArea, referenceKeys, paletteKey]
  );

  const seriesTotals = React.useMemo(() => {
    const totals: Record<string, number> = {};
    series.forEach(({ key, data }) => {
      totals[key] = legendValue === 'last' ? data[data.length - 1] ?? 0 : data.reduce((s, v) => s + (v ?? 0), 0);
    });
    return totals;
  }, [series, legendValue]);

  const compactFormat = compactFormatProp ?? compactCurrency;
  // A caller's compact formatter wins over plain 'int' labels (200M, not 200000000).
  const yTickFormat: YTickFormat = compactFormatProp ?? (integerY ? 'int' : compactCurrency);
  const base = baseChartOptions((raw) => format(Number(raw)), { stacked, integerY, yTickFormat });
  // A single column (e.g. one selected day) otherwise pins its point/bar to the
  // y-axis edge — offset the category axis so it sits centered in its band. Only
  // for the degenerate single-point case, so multi-point line/area charts still
  // span edge-to-edge.
  const singleColumn = labels.length === 1;
  const options = {
    ...base,
    // Bars are fat enough to hit directly; snap-to-nearest reads as a phantom
    // tooltip on sparse data. Scoped to the tooltip plugin only — the global
    // interaction stays intersect:false so hover/tooltip still reach zero-value
    // columns and 0-radius line points. (The drill in onClick does NOT lean on
    // that loose mode — it runs its own strict hit test below.)
    ...(isBar ? { plugins: { ...base.plugins, tooltip: { ...base.plugins.tooltip, mode: 'index' as const, intersect: true } } } : {}),
    ...(singleColumn ? { scales: { ...base.scales, x: { ...base.scales.x, offset: true } } } : {}),
    ...(onSelectPoint
      ? {
          onClick: (e: any, _els: unknown, chart: any) => {
            if (isBar) {
              const hit = chart.getElementsAtEventForMode(e, 'index', { intersect: true }, false);
              if (hit.length) onSelectPoint(labels[hit[0].index], hit[0].index);
              return;
            }
            const { chartArea, scales } = chart;
            const { x, y } = e;
            if (!chartArea || x < chartArea.left || x > chartArea.right || y < chartArea.top || y > chartArea.bottom) return;
            const i = Math.round(scales.x.getValueForPixel(x));
            if (!(i >= 0) || i >= labels.length) return;
            const stackTop = series.reduce((sum, ds, di) => (chart.isDatasetVisible(di) ? sum + (ds.data[i] ?? 0) : sum), 0);
            if (stackTop <= 0 || y < scales.y.getPixelForValue(stackTop)) return;
            onSelectPoint(labels[i], i);
          },
        }
      : {}),
  };

  // End-of-line value labels: the most recent point of each series, drawn just
  // past the last datum so the eye lands on "where each series ended up".
  const endLabels = React.useMemo(
    () => ({
      id: 'lineEndLabels',
      afterDatasetsDraw(chart: any) {
        const { ctx } = chart;
        ctx.save();
        ctx.font = '600 10px sans-serif';
        ctx.textAlign = 'left';
        ctx.textBaseline = 'middle';
        chart.data.datasets.forEach((ds: any, di: number) => {
          if (!chart.isDatasetVisible(di)) return;
          const meta = chart.getDatasetMeta(di);
          const last = meta?.data?.[meta.data.length - 1];
          const val = ds.data?.[ds.data.length - 1];
          if (!last || val == null) return;
          ctx.fillStyle = ds.borderColor || 'rgba(0,0,0,0.6)';
          ctx.fillText(format(Number(val)), Math.min(last.x + 6, chart.chartArea.right - 2), last.y);
        });
        ctx.restore();
      },
    }),
    // format is stable per render; intentionally recompute when it changes
    [format]
  );

  const customPlugins = isBar ? [stackedTotalLabels(compactFormat), averageLine(compactFormat)] : [endLabels];
  const swatchRadius = isBar ? 2 : '50%';

  return (
    <Box id={id} sx={{ minWidth: 0 }}>
      <Box sx={{ position: 'relative', height, width: '100%', minWidth: 0, overflow: 'hidden' }}>
        {isBar ? (
          <BarChart labels={labels} dataset={datasets} options={options} customPlugins={customPlugins} maxHeight={height} />
        ) : (
          <SeriesChart labels={labels} dataset={datasets} options={options} customPlugins={customPlugins} maxHeight={height} />
        )}
      </Box>
      {showLegend && (
        <Box sx={{ display: 'flex', flexWrap: 'wrap', gap: 'var(--ds-space-2) var(--ds-space-4)', mt: 'var(--ds-space-2)' }}>
          {series.map(({ key }, i) => (
            <Box
              key={key}
              sx={{
                display: 'inline-flex',
                alignItems: 'center',
                gap: 'var(--ds-space-1)',
                fontSize: 'var(--ds-text-caption)',
                color: 'var(--ds-gray-600)',
              }}
            >
              <Box sx={{ width: 9, height: 9, borderRadius: swatchRadius, backgroundColor: colorFor(key, i), flexShrink: 0 }} />
              <Box component='span'>{key}</Box>
              <Box
                component='span'
                title={legendFormat ? format(seriesTotals[key] ?? 0) : undefined}
                sx={{ color: 'var(--ds-gray-400)', fontVariantNumeric: 'tabular-nums' }}
              >
                {(legendFormat ?? format)(seriesTotals[key] ?? 0)}
              </Box>
            </Box>
          ))}
        </Box>
      )}
    </Box>
  );
}

export default TimeSeriesChart;
