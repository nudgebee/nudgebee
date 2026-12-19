import React from 'react';

// Type shadow for the DS FilterDropdown.jsx — the runtime component is a JS
// file with PropTypes only. Without this declaration TypeScript infers the
// `options`/`value` types from the default param values (`options = []`) and
// narrows them to `never[]`, breaking every typed call site.
interface FilterDropdownProps {
  id?: string;
  label?: string;
  placeholder?: string;
  options?: any[];
  value?: any;
  multiple?: boolean;
  grouped?: boolean;
  groupIcon?: (groupKey: string) => React.ReactNode;
  freeSolo?: boolean;
  clearable?: boolean;
  disablePortal?: boolean;
  showSelectedIcon?: boolean;
  onSelect?: (event: any, value: any) => void;
  onOpen?: () => void;
  disabled?: boolean;
  isOptionsLoading?: boolean;
  limitTag?: number;
  size?: 'sm' | 'md' | 'lg';
  sx?: object;
  searchPlaceholder?: string;
  required?: boolean;
  selectionWithinGroup?: boolean;
  popoverAlign?: 'left' | 'right';
  /** Panel width; defaults to the trigger width with a 220px floor. */
  popoverWidth?: string | number;
  /** Cut long option labels in the middle instead of the end, keeping their last characters. */
  middleEllipsis?: boolean;
  /** Icon-only trigger: a 24px square showing just this icon; `label` becomes its aria-label. */
  icon?: React.ReactNode;
  /** Controlled search text; kept when the panel closes and always shows the search box. */
  searchValue?: string;
  /** Fires with the search text as the user types. */
  onSearchChange?: (search: string) => void;
}

declare const FilterDropdown: React.FC<FilterDropdownProps>;
export default FilterDropdown;

interface MoreFiltersButtonProps {
  count?: number;
  expanded?: boolean;
  onClick?: () => void;
}

export declare const MoreFiltersButton: React.FC<MoreFiltersButtonProps>;
