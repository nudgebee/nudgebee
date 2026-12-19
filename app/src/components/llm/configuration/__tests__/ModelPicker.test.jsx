import React from 'react';
import { render, screen, fireEvent } from '@testing-library/react';
import ModelPicker, { catalogOptions, GROUP_TESTED, GROUP_UNTESTED, GROUP_DEPRECATED, GROUP_CUSTOM } from '../ModelPicker';
import apiAskNudgebee from '@api1/ask-nudgebee';

jest.mock('@api1/ask-nudgebee', () => ({
  __esModule: true,
  default: { listEvalTestedModels: jest.fn() },
}));

// A native select stands in for the design-system one; the extra input stands
// in for typing an unmatched name and picking "Add …".
jest.mock('@ui/Select', () => ({
  __esModule: true,
  Select: ({ id, options, value, onChange, onCreateOption }) => (
    <>
      <select data-testid={id} value={value || ''} onChange={(e) => onChange(e.target.value)}>
        <option value=''>-</option>
        {options.map((o) => (
          <option key={o.value} value={o.value}>
            {o.label}
          </option>
        ))}
      </select>
      {onCreateOption && <input data-testid={`${id}-create`} onChange={(e) => onCreateOption(e.target.value)} />}
    </>
  ),
}));

// Shape of ai_list_eval_tested_models: one entry per model, with the callable
// names for the requested provider and whether each was tested through it.
const catalog = [
  { model: 'gemini-3.8-flash', display_name: 'Gemini 3.8 Flash', deprecated: false, names: [{ name: 'gemini-3.8-flash', tested: true }] },
  { model: 'gemini-2.5-pro', display_name: 'Gemini 2.5 Pro', deprecated: true, names: [{ name: 'gemini-2.5-pro', tested: true }] },
  {
    model: 'claude-sonnet-4-6',
    display_name: 'Claude Sonnet 4.6',
    deprecated: false,
    names: [
      { name: 'claude-sonnet-4-6', tested: true },
      { name: 'anthropic/claude-sonnet-4.6', tested: false },
    ],
  },
];

describe('catalogOptions', () => {
  it('orders tested, then evaluated-elsewhere, then deprecated, and marks the last two', () => {
    expect(catalogOptions(catalog).map((o) => [o.value, o.group])).toEqual([
      ['gemini-3.8-flash', GROUP_TESTED],
      ['claude-sonnet-4-6', GROUP_TESTED],
      ['anthropic/claude-sonnet-4.6', GROUP_UNTESTED],
      ['gemini-2.5-pro', GROUP_DEPRECATED],
    ]);
    expect(catalogOptions(catalog).find((o) => o.value === 'gemini-2.5-pro').label).toMatch(/deprecated/);
    expect(catalogOptions(catalog).find((o) => o.value === 'anthropic/claude-sonnet-4.6').label).toMatch(/another provider/);
  });

  it('drops excluded names (case-insensitively) and tolerates a missing catalog', () => {
    expect(catalogOptions(catalog, ['GEMINI-3.8-flash']).map((o) => o.value)).not.toContain('gemini-3.8-flash');
    expect(catalogOptions(null)).toEqual([]);
    expect(catalogOptions([{ model: 'x', names: null }])).toEqual([]);
  });
});

describe('ModelPicker', () => {
  beforeEach(() => {
    jest.clearAllMocks();
  });

  it('lists the catalog for the provider and reports a pick', async () => {
    apiAskNudgebee.listEvalTestedModels.mockResolvedValue({ data: { models: catalog } });
    const onChange = jest.fn();
    render(<ModelPicker provider='googleai' value='' onChange={onChange} />);

    expect(await screen.findByRole('option', { name: 'gemini-3.8-flash' })).toBeInTheDocument();
    expect(apiAskNudgebee.listEvalTestedModels).toHaveBeenCalledWith({ provider: 'googleai', region: '' });
    fireEvent.change(screen.getByTestId('llm-model-picker'), { target: { value: 'gemini-3.8-flash' } });
    expect(onChange).toHaveBeenCalledWith('gemini-3.8-flash');
  });

  it('accepts a typed name that is not in the catalog and keeps it as an option', async () => {
    apiAskNudgebee.listEvalTestedModels.mockResolvedValue({ data: { models: catalog } });
    const onChange = jest.fn();
    render(<ModelPicker provider='googleai' value='' onChange={onChange} />);
    await screen.findByRole('option', { name: 'gemini-3.8-flash' });

    fireEvent.change(screen.getByTestId('llm-model-picker-create'), { target: { value: '  gemini-4-preview  ' } });
    expect(onChange).toHaveBeenCalledWith('gemini-4-preview');
    expect(await screen.findByRole('option', { name: 'gemini-4-preview' })).toBeInTheDocument();
    expect(catalogOptions(catalog).some((o) => o.group === GROUP_CUSTOM)).toBe(false);
  });

  it('falls back to a text field with a hint when the provider has no catalog', async () => {
    apiAskNudgebee.listEvalTestedModels.mockResolvedValue({ data: { models: [] } });
    const onChange = jest.fn();
    render(<ModelPicker provider='azure' value='' onChange={onChange} />);

    const input = await screen.findByLabelText(/model name/i);
    expect(screen.getByText(/no eval-tested list for azure openai yet/i)).toBeInTheDocument();
    expect(screen.getByText(/deployment name/i)).toBeInTheDocument();
    fireEvent.change(input, { target: { value: 'my-gpt-deployment' } });
    expect(onChange).toHaveBeenCalledWith('my-gpt-deployment');
    expect(screen.queryByTestId('llm-model-picker-create')).not.toBeInTheDocument();
  });

  it('treats a failed catalog fetch like an empty one', async () => {
    apiAskNudgebee.listEvalTestedModels.mockRejectedValue(new Error('boom'));
    render(<ModelPicker provider='openai' value='' onChange={() => {}} />);
    expect(await screen.findByLabelText(/model name/i)).toBeInTheDocument();
  });

  it('refetches when the region changes (Bedrock names depend on it)', async () => {
    apiAskNudgebee.listEvalTestedModels.mockResolvedValue({ data: { models: catalog } });
    const { rerender } = render(<ModelPicker provider='bedrock' region='us-east-1' value='' onChange={() => {}} />);
    await screen.findByRole('option', { name: 'gemini-3.8-flash' });
    rerender(<ModelPicker provider='bedrock' region='eu-west-1' value='' onChange={() => {}} />);
    expect(apiAskNudgebee.listEvalTestedModels).toHaveBeenLastCalledWith({ provider: 'bedrock', region: 'eu-west-1' });
  });
});
