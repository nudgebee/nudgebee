import { useState } from 'react';
import { act, renderHook } from '@testing-library/react';
import type { WorkflowSettings } from '@components/workflow/types';
import { useSettingsFromWorkflow } from '../useSettingsFromWorkflow';

const initialSettings: WorkflowSettings = {
  timeout: '5m',
  maxInterval: '1m',
  retries: 3,
  inputs: [],
  outputs: {},
  tags: [],
  status: 'ACTIVE',
  description: '',
  aiInvocable: false,
  aiAutoApprove: false,
  llmDescription: '',
};

const slackChannel = { id: 'slack_channel', type: 'string' as const, description: '', default: '' };
const secondInput = { id: 'second_input', type: 'string' as const, description: '', default: '' };

const loaded = (inputs: any[]) => ({ name: 'Original', definition: { timeout: '10m', inputs }, tags: {} });

const setup = (workflow: ReturnType<typeof loaded>) =>
  renderHook(
    ({ data }) => {
      const [settings, setSettings] = useState<WorkflowSettings>(initialSettings);
      useSettingsFromWorkflow(data, setSettings);
      return { settings, setSettings };
    },
    { initialProps: { data: workflow as any } }
  );

describe('useSettingsFromWorkflow', () => {
  it('syncs settings from the loaded definition', () => {
    const { result } = setup(loaded([slackChannel]));

    expect(result.current.settings.timeout).toBe('10m');
    expect(result.current.settings.inputs).toEqual([slackChannel]);
  });

  it.each([
    ['rename', (w: any) => ({ ...w, name: 'Renamed' })],
    ['id assigned after create', (w: any) => ({ ...w, id: 'new-id' })],
  ])('keeps inputs applied in Settings across a %s', (_label, patch) => {
    const workflow = loaded([slackChannel]);
    const { result, rerender } = setup(workflow);

    act(() => result.current.setSettings((prev) => ({ ...prev, inputs: [slackChannel, secondInput] })));
    rerender({ data: patch(workflow) });

    expect(result.current.settings.inputs).toEqual([slackChannel, secondInput]);
  });

  it('resyncs when a new definition arrives (reload / JSON apply)', () => {
    const workflow = loaded([]);
    const { result, rerender } = setup(workflow);

    act(() => result.current.setSettings((prev) => ({ ...prev, inputs: [secondInput] })));
    rerender({ data: { ...workflow, definition: { timeout: '10m', inputs: [slackChannel] } } });

    expect(result.current.settings.inputs).toEqual([slackChannel]);
  });
});
