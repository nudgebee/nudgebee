/**
 * Accordion.
 * Spec:        app/design-system/primitives/layout/accordion.html
 * Variants:    density = 'sm' | 'md'
 *              selection = 'single' | 'multi'
 *              variant = 'default' | 'quiet'
 *              composition = 'label' | 'label+meta' | 'icon+label+meta' (auto from items[i] shape)
 *
 *
 * Don't (per spec):
 *   - Don't use Accordion for < 3 rows. Two collapsibles are just two Cards.
 *   - Don't put a critical setting inside a closed-by-default Accordion.
 */
import * as React from 'react';
import { Accordion as MuiAccordion, AccordionDetails as MuiAccordionDetails, AccordionSummary as MuiAccordionSummary } from '@mui/material';
import KeyboardArrowRightIcon from '@mui/icons-material/KeyboardArrowRight';

export type AccordionDensity = 'sm' | 'md';
export type AccordionSelection = 'single' | 'multi';
/** `quiet` is for long reading surfaces: no dividers (rows are separated by space), semibold
 *  headings, a chevron that marks open (brand navy) vs closed (light blue), and no grey hover
 *  or focus fill. */
export type AccordionVariant = 'default' | 'quiet';

export interface AccordionItem {
  id: string;
  label: React.ReactNode;
  /** Optional secondary line rendered below the label */
  description?: React.ReactNode;
  /** Optional right-aligned chip / status / count */
  meta?: React.ReactNode;
  /** Optional left-aligned icon */
  icon?: React.ReactNode;
  /** Body content; lazy-mounted only when expanded */
  body: React.ReactNode;
  disabled?: boolean;
}

export interface AccordionProps {
  items: AccordionItem[];
  selection?: AccordionSelection;
  density?: AccordionDensity;
  variant?: AccordionVariant;
  /** Initial open ids (uncontrolled). Ignored when `expandedIds` is set. */
  defaultExpandedIds?: string[];
  /** Controlled open ids; pair with `onExpandedChange`. */
  expandedIds?: string[];
  onExpandedChange?: (next: string[]) => void;
}

const DENSITY_PADDING: Record<AccordionDensity, { summary: string; body: string; fontSize: string }> = {
  sm: { summary: 'var(--ds-space-2) var(--ds-space-3)', body: 'var(--ds-space-3)', fontSize: 'var(--ds-text-small)' },
  md: { summary: 'var(--ds-space-3) var(--ds-space-4)', body: 'var(--ds-space-4)', fontSize: 'var(--ds-text-body)' },
};

export function Accordion({
  items,
  selection = 'multi',
  density = 'md',
  variant = 'default',
  defaultExpandedIds = [],
  expandedIds,
  onExpandedChange,
}: AccordionProps) {
  const isControlled = expandedIds !== undefined;
  const [internal, setInternal] = React.useState<string[]>(defaultExpandedIds);
  const open = isControlled ? expandedIds! : internal;

  const setOpen = (next: string[]) => {
    if (!isControlled) setInternal(next);
    onExpandedChange?.(next);
  };

  const toggle = (id: string) => {
    if (open.includes(id)) {
      setOpen(open.filter((x) => x !== id));
    } else if (selection === 'single') {
      setOpen([id]);
    } else {
      setOpen([...open, id]);
    }
  };

  const d = DENSITY_PADDING[density];
  const quiet = variant === 'quiet';

  return (
    <div style={{ width: '100%' }}>
      {items.map((item) => {
        const isOpen = open.includes(item.id);
        return (
          <MuiAccordion
            key={item.id}
            expanded={isOpen}
            disabled={item.disabled}
            disableGutters
            elevation={0}
            square
            onChange={() => !item.disabled && toggle(item.id)}
            sx={{
              backgroundColor: 'var(--ds-background-100)',
              borderBottom: quiet ? 'none' : '1px solid var(--ds-gray-200)',
              '&:before': { display: 'none' },
              '&.Mui-expanded': { margin: 0 },
            }}
          >
            <MuiAccordionSummary
              expandIcon={
                <KeyboardArrowRightIcon
                  sx={{
                    fontSize: density === 'sm' ? 16 : 18,
                    color: quiet ? (isOpen ? 'var(--ds-brand-600)' : 'var(--ds-blue-400)') : 'var(--ds-gray-600)',
                    transition: 'transform var(--ds-motion-micro) var(--ds-motion-ease), color var(--ds-motion-micro) var(--ds-motion-ease)',
                  }}
                />
              }
              sx={{
                padding: quiet ? 'var(--ds-space-3) 0' : d.summary,
                minHeight: 'unset',
                '& .MuiAccordionSummary-content': {
                  margin: 0,
                  display: 'flex',
                  alignItems: 'center',
                  gap: 'var(--ds-space-2)',
                },
                '& .MuiAccordionSummary-content.Mui-expanded': { margin: 0 },
                '& .MuiAccordionSummary-expandIconWrapper': {
                  transform: 'rotate(0deg)',
                  '&.Mui-expanded': { transform: 'rotate(90deg)' },
                  order: -1,
                  marginRight: 'var(--ds-space-1)',
                },
                ...(quiet
                  ? {
                      '&:hover, &.Mui-focusVisible': { backgroundColor: 'transparent' },
                      '&.Mui-focusVisible': { outline: '2px solid var(--ds-blue-500)', outlineOffset: '-2px' },
                      '&:hover .MuiAccordionSummary-expandIconWrapper svg': { color: 'var(--ds-brand-600)' },
                    }
                  : { '&:hover': { backgroundColor: 'var(--ds-gray-100)' } }),
              }}
            >
              {item.icon && (
                <span style={{ display: 'inline-flex', alignItems: 'center' }} aria-hidden='true'>
                  {item.icon}
                </span>
              )}
              <span style={{ flex: 1, textAlign: 'left' }}>
                <span
                  style={{
                    display: 'block',
                    fontSize: quiet ? 'var(--ds-text-body-lg)' : d.fontSize,
                    fontWeight: (quiet ? 'var(--ds-font-weight-semibold)' : 'var(--ds-font-weight-medium)') as React.CSSProperties['fontWeight'],
                    color: 'var(--ds-gray-700)',
                  }}
                >
                  {item.label}
                </span>
                {item.description && (
                  <span
                    style={{
                      display: 'block',
                      fontSize: 'var(--ds-text-caption)',
                      fontWeight: 'var(--ds-font-weight-regular)' as React.CSSProperties['fontWeight'],
                      color: 'var(--ds-gray-400)',
                    }}
                  >
                    {item.description}
                  </span>
                )}
              </span>
              {item.meta !== undefined && (
                <span
                  style={{
                    marginLeft: 'auto',
                    fontSize: 'var(--ds-text-small)',
                    color: 'var(--ds-gray-600)',
                  }}
                >
                  {item.meta}
                </span>
              )}
            </MuiAccordionSummary>
            <MuiAccordionDetails sx={quiet ? { padding: '0 0 var(--ds-space-2) var(--ds-space-5)' } : { padding: d.body, paddingTop: 0 }}>
              {isOpen ? item.body : null}
            </MuiAccordionDetails>
          </MuiAccordion>
        );
      })}
    </div>
  );
}

export default Accordion;
