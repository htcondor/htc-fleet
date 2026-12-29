import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { api, type Machine } from '@/lib/api';
import { AgentRequests } from './AgentRequests';

type Requests = NonNullable<Machine['agent_requests']>;
const machine = { id: 'h-1', label: 'Spark' } as unknown as Machine;
const show = (r: Requests) =>
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <AgentRequests machine={machine} requests={r} />
    </QueryClientProvider>,
  );

describe('AgentRequests', () => {
  afterEach(() => vi.restoreAllMocks());

  it('asks for the goroutines', async () => {
    const ask = vi.spyOn(api, 'askGoroutines').mockResolvedValue(undefined);
    show({ known: true, goroutines: null, restart: null });
    expect(screen.getByText(/the machine is not restarted/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: "Log htc-zygote's goroutines" }));
    await waitFor(() => expect(ask).toHaveBeenCalledWith('h-1'));
  });

  it('restarts htc-zygote only once confirmed, and says what stays', async () => {
    // jsdom has no modal dialogs.
    HTMLDialogElement.prototype.showModal ??= function (this: HTMLDialogElement) {
      this.setAttribute('open', '');
    };
    const restart = vi.spyOn(api, 'restartHTCZygote').mockResolvedValue(undefined);
    show({ known: true, goroutines: null, restart: null });
    fireEvent.click(screen.getByRole('button', { name: 'Restart htc-zygote' }));
    expect(restart).not.toHaveBeenCalled();
    const dialog = within(screen.getByRole('dialog'));
    expect(dialog.getByText('Only the htc-zygote program restarts. Containers keep running, and the machine is not restarted.')).toBeInTheDocument();
    fireEvent.click(dialog.getByRole('button', { name: 'Restart htc-zygote' }));
    await waitFor(() => expect(restart).toHaveBeenCalledWith('h-1'));
  });

  it('shows what waits for the machine', () => {
    show({ known: true, goroutines: '2026-12-28T15:20:00Z', restart: '2026-12-28T15:21:00Z' });
    expect(screen.getByText(/Goroutines asked for/)).toBeInTheDocument();
    expect(screen.getByText(/Restart of htc-zygote asked for/)).toBeInTheDocument();
  });

  it('offers nothing to an htc-zygote that cannot do it', () => {
    show({ known: false, goroutines: null, restart: null });
    for (const b of screen.getAllByRole('button')) expect(b).toBeDisabled();
    expect(screen.getByText("This machine's version of htc-zygote cannot do these.")).toBeInTheDocument();
  });
});
