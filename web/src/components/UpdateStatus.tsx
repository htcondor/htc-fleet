'use client';

import type { RepositoryTrust, Updates } from '@/lib/api';
import { count, dateTime } from '@/lib/format';
import { Impacts } from './Impacts';
import { ErrorText, Notice } from './ui';

// spread turns Go's way of writing a duration into words.
export function spread(d: string): string {
  const hours = Number(d.match(/(\d+)h/)?.[1] ?? 0);
  const minutes = Number(d.match(/(\d+)m/)?.[1] ?? 0);
  if (hours > 0 && hours % 24 === 0 && minutes === 0) return count(hours / 24, 'day');
  return [hours > 0 && count(hours, 'hour'), minutes > 0 && count(minutes, 'minute')].filter(Boolean).join(' and ') || d;
}

// UpdateStatus says how the update of htc-zygote is going.
export function UpdateStatus({ updates: u, onResume, pending, error }: { updates: Updates; onResume: () => void; pending: boolean; error: Error | null }) {
  if (u.problem) {
    return (
      <Notice tone="busy" title="No htc-zygote update is available.">
        <p className="break-words">Reason: {u.problem}.</p>
      </Notice>
    );
  }
  return (
    <div className="space-y-3 text-sm">
      <p>
        Current version: <strong className="break-all">{u.version}</strong>.{' '}
        {u.behind === 0 ? 'All machines are up to date.' : `${u.behind} of ${count(u.behind + u.current, 'machine')} ${u.behind === 1 ? 'is' : 'are'} behind.`}
      </p>
      {u.behind > 0 && (u.offered > 0 || u.package > 0 || u.off > 0 || u.no_package > 0) && (
        <ul className="list-disc pl-5">
          {u.offered > 0 && <li>{count(u.offered, 'machine')} offered the update</li>}
          {u.package > 0 && <li>{count(u.package, 'machine')} updated by a package manager</li>}
          {u.off > 0 && <li>{count(u.off, 'machine')} with updates turned off by the owner</li>}
          {u.no_package > 0 && <li>{count(u.no_package, 'Mac')} waiting for a version with a Mac package; this one has none</li>}
        </ul>
      )}
      {!u.offer ? (
        <p>Updates are turned off in the repository.</p>
      ) : u.stopped_at ? (
        <Notice tone="bad" title="This update is stopped.">
          <p className="mb-2 break-words">
            {u.stopped_reason}. Not offered since {dateTime(u.stopped_at)}.
          </p>
          <p className="mb-2">Resumed, it goes on without the machines that failed. Update now, on the page of one of them, has it try again.</p>
          <ErrorText error={error} />
          <button type="button" className="btn" disabled={pending} onClick={onResume}>
            Resume the update
          </button>
        </Notice>
      ) : (
        <p>
          The update rolls out over {spread(u.spread)}
          {u.only_profiles.length > 0 && `, only to machines with the profile ${u.only_profiles.join(' or ')}`}. It stops if{' '}
          {count(u.stop_after, 'machine')} fail to install it.
        </p>
      )}
      {u.failing.length > 0 && (
        <div>
          <p className="mb-2 font-medium">Machines that failed to update</p>
          <Impacts list={u.failing} prefix="failing" label="Machines that failed to update" />
        </div>
      )}
      {u.excused.length > 0 && (
        <div>
          <p className="mb-2 font-medium">Machines the update went on without</p>
          <Impacts list={u.excused} prefix="excused" label="Machines the update went on without" />
        </div>
      )}
      <RepositoryKey trust={u.repository} />
    </div>
  );
}

const trustLists: { key: 'recent' | 'silent' | 'unknown' | 'older'; title: string }[] = [
  { key: 'recent', title: 'Trust the service, reported in the last 11 minutes' },
  { key: 'silent', title: 'Trust the service, not heard from in the last 11 minutes' },
  { key: 'unknown', title: 'Cannot tell which keys they trust' },
  { key: 'older', title: 'Packages of htc-zygote that do not say which keys they trust' },
];

// RepositoryKey says how many machines still trust the service's own key for
// its apt and dnf repository.
function RepositoryKey({ trust: r }: { trust: RepositoryTrust }) {
  return (
    <div className="space-y-3">
      <p className="font-medium">The service&apos;s repository key</p>
      <p>
        {r.signs ? 'The service signs the package indexes with its own key too.' : 'The service does not sign the package indexes with its own key.'}{' '}
        {r.service_key === 0
          ? 'No machine reports that it trusts that key or takes keys from the service.'
          : `${count(r.service_key, 'machine')} still ${r.service_key === 1 ? 'trusts it or takes keys from the service' : 'trust it or take keys from the service'}.`}
      </p>
      {trustLists.map(
        ({ key, title }) =>
          r[key].length > 0 && (
            <div key={key}>
              <p className="mb-2">{title}</p>
              <Impacts list={r[key]} prefix={`trust-${key}`} label={title} />
            </div>
          ),
      )}
    </div>
  );
}
