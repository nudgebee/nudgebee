// Helpers for alerts that fired inside a maintenance window (#44131). The window only
// pauses notifications; priority, incidents, automations and AI investigation are
// unchanged. The backend marks such alerts with score_factors.notifications_paused = true
// plus maintenance_rule_id / maintenance_rule_name / maintenance_window.

type Factors = Record<string, any> | null | undefined;

// parseFactors: score_factors arrives as an object or a JSON string.
function parseFactors(factors: unknown): Record<string, any> {
  if (!factors) return {};
  if (typeof factors === 'string') {
    try {
      const parsed = JSON.parse(factors);
      return parsed && typeof parsed === 'object' ? parsed : {};
    } catch {
      return {};
    }
  }
  return typeof factors === 'object' ? (factors as Record<string, any>) : {};
}

// maintenanceInfoFor: the rule name and window summary when notifications are paused, or null.
export function maintenanceInfoFor(factors: Factors | string): { name: string; window: string } | null {
  const f = parseFactors(factors);
  if (f.notifications_paused !== true) return null;
  const name = typeof f.maintenance_rule_name === 'string' ? f.maintenance_rule_name.trim() : '';
  const window = typeof f.maintenance_window === 'string' ? f.maintenance_window.trim() : '';
  return { name, window };
}

// maintenanceNoteFor: "Notifications paused: maintenance window — <rule> (<window>)", or null.
export function maintenanceNoteFor(factors: Factors | string): string | null {
  const info = maintenanceInfoFor(factors);
  if (!info) return null;
  let note = 'Notifications paused: maintenance window';
  if (info.name) note += ` — ${info.name}`;
  if (info.window) note += ` (${info.window})`;
  return note;
}
