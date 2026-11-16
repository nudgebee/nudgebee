import { maintenanceInfoFor, maintenanceNoteFor } from '@components/common/widgets/maintenanceNote';

const paused = {
  maintenance_rule_id: 'r1',
  maintenance_rule_name: 'Site X patching',
  maintenance_window: 'Sun 02:00–06:00 Asia/Dubai',
  notifications_paused: true,
};

describe('maintenanceNoteFor', () => {
  it('names the rule and window when notifications are paused', () => {
    expect(maintenanceNoteFor(paused)).toBe('Notifications paused: maintenance window — Site X patching (Sun 02:00–06:00 Asia/Dubai)');
  });

  it('reads score factors passed as a JSON string', () => {
    expect(maintenanceNoteFor(JSON.stringify(paused))).toBe(
      'Notifications paused: maintenance window — Site X patching (Sun 02:00–06:00 Asia/Dubai)'
    );
  });

  it('is null unless notifications_paused is true', () => {
    expect(maintenanceNoteFor({ ...paused, notifications_paused: false })).toBeNull();
    expect(maintenanceNoteFor({ maintenance_rule_name: 'Site X patching' })).toBeNull();
    // The old P3 contract no longer counts as a paused alert.
    expect(maintenanceNoteFor({ authority: 'maintenance_window', scoring_path: 'maintenance_window' })).toBeNull();
    expect(maintenanceNoteFor(null)).toBeNull();
    expect(maintenanceNoteFor('not json')).toBeNull();
  });

  it('falls back to the bare label when name and window are missing', () => {
    expect(maintenanceNoteFor({ notifications_paused: true })).toBe('Notifications paused: maintenance window');
    expect(maintenanceInfoFor({ notifications_paused: true })).toEqual({ name: '', window: '' });
  });
});
