import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { Component, type ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Machine } from '@/lib/api';
import { shortImage } from '@/lib/format';
import linux from '@/testdata/machines/linux.json';
import mac from '@/testdata/machines/mac.json';
import wsl from '@/testdata/machines/wsl.json';
import { MachinePage } from './MachinePage';

// What the service answers, by path, for a machine of each kind, from
// TestMachinePages in internal/fleetd/server.
const pages: Record<string, Record<string, unknown>> = { linux, mac, wsl };

vi.mock('next/navigation', async () => {
  const { useSyncExternalStore } = await import('react');
  const changes = new Set<() => void>();
  const replace = window.history.replaceState.bind(window.history);
  window.history.replaceState = (...args) => {
    replace(...args);
    changes.forEach((f) => f());
  };
  const subscribe = (f: () => void) => {
    changes.add(f);
    return () => changes.delete(f);
  };
  return {
    useParams: () => ({ id: '_' }),
    usePathname: () => window.location.pathname,
    useSearchParams: () => new URLSearchParams(useSyncExternalStore(subscribe, () => window.location.search)),
    useRouter: () => ({ push: vi.fn(), replace: vi.fn() }),
  };
});

// Caught keeps what the page threw, which would otherwise only be logged.
class Caught extends Component<{ children: ReactNode; onError: (e: Error) => void }, { failed: boolean }> {
  state = { failed: false };
  static getDerivedStateFromError() {
    return { failed: true };
  }
  componentDidCatch(e: Error) {
    this.props.onError(e);
  }
  render() {
    return this.state.failed ? null : this.props.children;
  }
}

let asked: string[] = [];
let unknown: string[] = [];

beforeEach(() => {
  asked = [];
  unknown = [];
});
afterEach(() => vi.unstubAllGlobals());

// serve answers the page's requests from what the service answered for the machine.
function serve(answers: Record<string, unknown>) {
  vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
    const { pathname } = new URL(input, 'https://fleet.example.org');
    const path = pathname.replace(/^\/web\/v1/, '');
    asked.push(`${init?.method ?? 'GET'} ${path}`);
    if ((init?.method ?? 'GET') === 'GET' && path in answers) return Response.json(answers[path]);
    unknown.push(`${init?.method ?? 'GET'} ${input}`);
    return Response.json({ error: 'not_found', message: 'Not in the test.' }, { status: 404 });
  });
}

describe.each(Object.keys(pages))('the page of a %s machine, as the service gives it', (kind) => {
  it('shows every section without an error', async () => {
    const answers = pages[kind];
    const m = answers[`/machines/${kind}`] as Machine;
    serve(answers);
    act(() => window.history.replaceState(null, '', `/machines/${kind}`));
    const errors: Error[] = [];
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={client}>
        <Caught onError={(e) => errors.push(e)}>
          <MachinePage />
        </Caught>
      </QueryClientProvider>,
    );
    await waitFor(() => expect(errors.length > 0 || screen.queryByRole('heading', { level: 1, name: m.label }) !== null).toBe(true));
    expect(errors.map(String)).toEqual([]);

    // Every section open, as a person may open them.
    for (const b of screen.getAllByRole('button', { expanded: false })) fireEvent.click(b);
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(errors.map(String)).toEqual([]);
    expect(unknown).toEqual([]);
    expect(asked).toContain(`GET /machines/${kind}`);

    expect(screen.getByText(m.state.text)).toBeInTheDocument();
    const release = within(screen.getByRole('region', { name: 'Release and components' }));
    for (const c of m.components) {
      const item = within(release.getByText(c.name, { selector: 'span' }).closest('li')!);
      expect(item.getByText(c.state)).toBeInTheDocument();
      expect(item.getByText(c.image ? shortImage(c.image) : c.program!)).toBeInTheDocument();
      if (c.error) expect(item.getByText(c.error)).toBeInTheDocument();
    }
    if (m.distress.length > 0) {
      const reports = within(screen.getByRole('region', { name: 'Reports from Windows' }));
      for (const d of m.distress) expect(reports.getByText(d.problem)).toBeInTheDocument();
    }
    const software = within(screen.getByRole('region', { name: 'Software running' }));
    for (const c of m.rendered) {
      const facts = within(software.getByText(c.name, { selector: 'summary' }).closest('details')!);
      expect(facts.getByText(c.program || c.image, { selector: 'code' })).toBeInTheDocument();
    }
  });
});

describe('the page of a machine whose htc-zygote is too old for its release', () => {
  it('says so, with the command to run and the version that the release needs', async () => {
    const command = 'sudo apt-get update && sudo apt-get install --only-upgrade htc-zygote';
    const m = {
      ...(linux['/machines/linux'] as Machine),
      state: { key: 'outdated', tone: 'busy', text: `Its htc-zygote (v0.1.0-rc.18) is older than chtc-spark 1 needs (v0.1.0). It does not update itself. On the machine, run: ${command}` },
      min_zygote: 'v0.1.0',
      zygote_command: command,
    };
    serve({ ...linux, '/machines/linux': m });
    act(() => window.history.replaceState(null, '', '/machines/linux'));
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <MachinePage />
      </QueryClientProvider>,
    );
    expect(await screen.findByText(m.state.text)).toBeInTheDocument();
    expect(screen.getAllByText('Needs an htc-zygote update').length).toBeGreaterThan(0);
    expect(screen.getByText(command, { selector: 'pre' })).toBeInTheDocument();
    expect(screen.getByText('htc-zygote v0.1.0 or later')).toBeInTheDocument();
  });
});

describe('the page of a machine that says why it does what it does', () => {
  it('shows its reason under what it does', async () => {
    const now = { state: 'owner', why: 'the owner is using the machine', since: '2000-01-01T00:00:00Z', reason: 'somebody is logged in' };
    serve({ ...linux, '/machines/linux/activity': { ...linux['/machines/linux/activity'], now } });
    act(() => window.history.replaceState(null, '', '/machines/linux'));
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <MachinePage />
      </QueryClientProvider>,
    );
    expect(await screen.findByText('Somebody is logged in')).toBeInTheDocument();
    expect(screen.getAllByText('In use by its owner').length).toBeGreaterThan(0);
  });
});

describe('the page of a revoked machine, for staff', () => {
  it('hides it from lists and shows it again', async () => {
    let m = { ...(linux['/machines/linux'] as Machine), state: { key: 'revoked', tone: 'idle', text: 'Revoked.' }, revoked_at: '2026-12-01T00:00:00Z' } as Machine;
    const sent: unknown[] = [];
    vi.stubGlobal('fetch', async (input: string, init?: RequestInit) => {
      const { pathname } = new URL(input, 'https://fleet.example.org');
      const path = pathname.replace(/^\/web\/v1/, '');
      if (init?.method === 'POST' && path === '/machines/linux/hidden') {
        const { hidden } = JSON.parse(String(init.body)) as { hidden: boolean };
        sent.push(hidden);
        m = { ...m, hidden_at: hidden ? '2026-12-02T00:00:00Z' : undefined };
        return Response.json({});
      }
      const answers: Record<string, unknown> = { ...linux, '/machines/linux': m };
      if (path in answers) return Response.json(answers[path]);
      return Response.json({ error: 'not_found', message: 'Not in the test.' }, { status: 404 });
    });
    act(() => window.history.replaceState(null, '', '/machines/linux'));
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <MachinePage />
      </QueryClientProvider>,
    );
    const section = within(await screen.findByRole('region', { name: 'Hide from lists' }));
    expect(screen.queryByRole('region', { name: 'Remove the machine' })).not.toBeInTheDocument();
    fireEvent.click(section.getByRole('button', { name: 'Hide' }));
    expect(await section.findByRole('button', { name: 'Show in lists' })).toBeInTheDocument();
    expect(screen.getByText(/^Hidden from lists by staff on/)).toBeInTheDocument();
    fireEvent.click(section.getByRole('button', { name: 'Show in lists' }));
    expect(await section.findByRole('button', { name: 'Hide' })).toBeInTheDocument();
    expect(screen.queryByText(/^Hidden from lists by staff on/)).not.toBeInTheDocument();
    expect(sent).toEqual([true, false]);
  });

  it('has nothing to hide for an active machine, nor for the owner', async () => {
    const owner = { ...(linux['/machines/linux'] as Machine), state: { key: 'revoked', tone: 'idle', text: 'Revoked.' }, staff: false } as Machine;
    for (const m of [linux['/machines/linux'] as Machine, owner]) {
      serve({ ...linux, '/machines/linux': m });
      act(() => window.history.replaceState(null, '', '/machines/linux'));
      const { unmount } = render(
        <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
          <MachinePage />
        </QueryClientProvider>,
      );
      expect(await screen.findByRole('heading', { level: 1, name: m.label })).toBeInTheDocument();
      expect(screen.queryByRole('region', { name: 'Hide from lists' })).not.toBeInTheDocument();
      unmount();
    }
  });
});
