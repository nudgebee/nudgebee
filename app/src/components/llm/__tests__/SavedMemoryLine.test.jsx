import React from 'react';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import SavedMemoryLine, { parseSavedMemories } from '../common/SavedMemoryLine';

const memoryDeleteSaved = jest.fn();
jest.mock('@api1/memory', () => ({ memoryDeleteSaved: (...a) => memoryDeleteSaved(...a) }));
const toast = { error: jest.fn(), info: jest.fn() };
jest.mock('@ui/Toast', () => ({ toast: { error: (...a) => toast.error(...a), info: (...a) => toast.info(...a) } }));
jest.mock('@ui/Button', () => ({
  Button: ({ children, onClick, disabled, ...p }) => (
    <button data-testid={p['data-testid']} disabled={disabled} onClick={onClick}>
      {children}
    </button>
  ),
}));

const added = { op: 'add', layer: 'team_knowledge', kind: 'team_fact', owner: 'team', source: 'user', description: 'checkout runs on pool B.' };
const updated = { op: 'update', layer: 'preference', owner: 'user', source: 'user', description: 'Show pod names only.' };
const metadata = JSON.stringify({ memory_saved: [added, updated] });

describe('SavedMemoryLine', () => {
  beforeEach(() => jest.clearAllMocks());

  it('reads the notes from message metadata', () => {
    expect(parseSavedMemories(metadata)).toHaveLength(2);
    expect(parseSavedMemories('{bad')).toEqual([]);
    expect(parseSavedMemories(JSON.stringify({ egressfilter: [] }))).toEqual([]);
  });

  it('shows nothing when the answer saved nothing', () => {
    const { container } = render(<SavedMemoryLine metadata={null} messageId='m1' />);
    expect(container).toBeEmptyDOMElement();
  });

  it('offers Undo for a new save only', () => {
    render(<SavedMemoryLine metadata={metadata} messageId='m1' />);
    expect(screen.getByText(/Saved to memory: “checkout runs on pool B\.”/)).toBeInTheDocument();
    expect(screen.getByText(/Updated memory: “Show pod names only\.”/)).toBeInTheDocument();
    expect(screen.getAllByTestId('saved-memory-undo')).toHaveLength(1);
  });

  it('Undo removes what this answer saved', async () => {
    memoryDeleteSaved.mockResolvedValue({ data: { removed: true }, errors: [] });
    render(<SavedMemoryLine metadata={metadata} messageId='m1' />);
    fireEvent.click(screen.getByTestId('saved-memory-undo'));
    await waitFor(() => expect(screen.getByText(/Removed from memory: “checkout runs on pool B\.”/)).toBeInTheDocument());
    expect(memoryDeleteSaved).toHaveBeenCalledWith({ messageId: 'm1', layer: 'team_knowledge', description: 'checkout runs on pool B.' });
    expect(screen.queryByTestId('saved-memory-undo')).not.toBeInTheDocument();
  });

  it('shows a memory undone earlier as removed after a reload', () => {
    render(<SavedMemoryLine metadata={JSON.stringify({ memory_saved: [{ ...added, removed: true }] })} messageId='m1' />);
    expect(screen.getByText(/Removed from memory: “checkout runs on pool B\.”/)).toBeInTheDocument();
    expect(screen.queryByTestId('saved-memory-undo')).not.toBeInTheDocument();
  });

  it('says so when there is nothing to remove', async () => {
    memoryDeleteSaved.mockResolvedValue({ data: { removed: false }, errors: [] });
    render(<SavedMemoryLine metadata={metadata} messageId='m1' />);
    fireEvent.click(screen.getByTestId('saved-memory-undo'));
    await waitFor(() => expect(toast.info).toHaveBeenCalled());
    expect(screen.getByText(/Saved to memory/)).toBeInTheDocument();
  });
});
