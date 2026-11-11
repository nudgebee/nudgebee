import { renderSlot } from '@lib/slots';

interface LayoutHeaderActionSlotProps {
  open: boolean;
  title: string;
  onClose: () => void;
  buttonTitle?: string;
  // Pre-select this tenant instead of the current one — see tenantSwitcherService.ts.
  recommendedTenantName?: string;
}

export const LayoutHeaderActionSlot = (props: LayoutHeaderActionSlotProps) => renderSlot('LayoutHeaderAction', props);
