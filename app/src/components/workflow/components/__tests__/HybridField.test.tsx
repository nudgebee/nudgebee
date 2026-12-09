import React from 'react';
import { render, screen } from '@testing-library/react';
import HybridField from '../HybridField';

const DNS = ['A', 'AAAA', 'MX'].map((v) => ({ label: v, value: v }));

const renderField = (value: string) => {
  const onChange = jest.fn();
  render(<HybridField fieldName='type' value={value} onChange={onChange} options={DNS} />);
  return onChange;
};

const isChecked = (name: RegExp) => screen.getByRole('radio', { name }).getAttribute('aria-checked') === 'true';

describe('HybridField saved values (#41340)', () => {
  it('keeps an exact match in select mode', () => {
    renderField('MX');
    expect(isChecked(/select/i)).toBe(true);
    expect(screen.getByRole('button', { name: 'MX' })).toBeInTheDocument();
  });

  it.each([['mx'], [' A '], ['{{ Inputs.type }}']])('shows %p as typed in expression mode, without rewriting it', (value) => {
    const onChange = renderField(value);
    expect(isChecked(/expression/i)).toBe(true);
    expect(screen.getByDisplayValue(value, { normalizer: (s) => s })).toBeInTheDocument();
    expect(onChange).not.toHaveBeenCalled();
  });
});
