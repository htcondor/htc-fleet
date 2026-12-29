'use client';

import { useState } from 'react';
import { ConfirmDialog } from '@/components/ConfirmDialog';
import { Ago, ErrorText, StaffOnly } from '@/components/ui';
import { api, type Machine } from '@/lib/api';
import { useChange } from '@/lib/hooks';

// AgentRequests lets staff ask a machine's htc-zygote for the stacks of its
// goroutines, or to restart the htc-zygote program. Nothing else on the
// machine restarts.
export function AgentRequests({ machine: m, requests: r }: { machine: Machine; requests: NonNullable<Machine['agent_requests']> }) {
  const [asking, setAsking] = useState(false);
  const goroutines = useChange(() => api.askGoroutines(m.id));
  const restart = useChange(() => api.restartHTCZygote(m.id), () => setAsking(false));
  return (
    <div className="mt-4 space-y-2 border-t border-line pt-4">
      <div className="flex flex-wrap items-center gap-3">
        <button type="button" className="btn" disabled={!r.known || goroutines.isPending} onClick={() => goroutines.mutate(undefined)}>
          Log htc-zygote&apos;s goroutines
        </button>
        <button type="button" className="btn" disabled={!r.known} onClick={() => setAsking(true)}>
          Restart htc-zygote
        </button>
        <StaffOnly />
      </div>
      <p className="text-sm text-muted">
        For a stuck htc-zygote. Logging the goroutines writes their stacks into htc-zygote&apos;s log. Restarting ends the htc-zygote program, which then starts
        again. Containers keep running, and the machine is not restarted.
      </p>
      {!r.known && <p className="text-sm text-muted">This machine&apos;s version of htc-zygote cannot do these.</p>}
      {r.goroutines && (
        <p className="text-sm">
          Goroutines asked for <Ago at={r.goroutines} />; waiting for the machine.
        </p>
      )}
      {r.restart && (
        <p className="text-sm">
          Restart of htc-zygote asked for <Ago at={r.restart} />; waiting for the machine.
        </p>
      )}
      <ErrorText error={goroutines.error} />
      {asking && (
        <ConfirmDialog
          title={`Restart htc-zygote on ${m.label}?`}
          confirmLabel="Restart htc-zygote"
          pending={restart.isPending}
          error={restart.error}
          onConfirm={() => restart.mutate(undefined)}
          onClose={() => setAsking(false)}
        >
          <p>Only the htc-zygote program restarts. Containers keep running, and the machine is not restarted.</p>
        </ConfirmDialog>
      )}
    </div>
  );
}
