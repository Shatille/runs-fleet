'use client';

import { useMemo } from 'react';
import { Instance } from '@/lib/types';
import { useSortable } from '@/hooks/use-sortable';
import TerminateInstanceButton from '@/components/terminate-instance-button';
import { isTerminable } from '@/lib/instance-state';

type InstanceSortField = 'instance_id' | 'state' | 'pool' | 'instance_type' | 'launch_time' | 'ami';

const INSTANCE_COMPARATORS: Record<InstanceSortField, (a: Instance, b: Instance) => number> = {
  instance_id: (a, b) => a.instance_id.localeCompare(b.instance_id),
  state: (a, b) => a.state.localeCompare(b.state),
  pool: (a, b) => (a.pool || '').localeCompare(b.pool || ''),
  instance_type: (a, b) => a.instance_type.localeCompare(b.instance_type),
  // Stale first: the reason to sort by AMI is to find what has not rolled over.
  ami: (a, b) => Number(b.ami_stale ?? false) - Number(a.ami_stale ?? false)
    || (a.image_id || '').localeCompare(b.image_id || ''),
  launch_time: (a, b) => {
    const da = a.launch_time ? new Date(a.launch_time).getTime() : 0;
    const db = b.launch_time ? new Date(b.launch_time).getTime() : 0;
    return da - db;
  },
};

interface InstancesTableProps {
  instances: Instance[];
  onTerminated: () => void;
  selected: Set<string>;
  onSelectionChange: (selected: Set<string>) => void;
}

export default function InstancesTable({
  instances,
  onTerminated,
  selected,
  onSelectionChange,
}: InstancesTableProps) {
  const comparators = useMemo(() => INSTANCE_COMPARATORS, []);
  const { sortedData, requestSort, getSortIndicator } = useSortable<Instance, InstanceSortField>(
    instances,
    'launch_time',
    'desc',
    comparators,
  );

  const selectable = useMemo(() => sortedData.filter(isTerminable), [sortedData]);
  const allSelected = selectable.length > 0 && selectable.every((i) => selected.has(i.instance_id));

  function toggleOne(id: string, checked: boolean) {
    const next = new Set(selected);
    if (checked) next.add(id);
    else next.delete(id);
    onSelectionChange(next);
  }

  function toggleAll(checked: boolean) {
    const next = new Set(selected);
    for (const inst of selectable) {
      if (checked) next.add(inst.instance_id);
      else next.delete(inst.instance_id);
    }
    onSelectionChange(next);
  }

  const thBase = 'px-4 py-3 text-left text-xs font-medium text-gray-500 dark:text-gray-400 uppercase tracking-wider';
  const thSortable = `${thBase} cursor-pointer select-none hover:text-gray-700 dark:hover:text-gray-300`;

  return (
    <div className="bg-white dark:bg-gray-800 shadow rounded-lg overflow-x-auto">
      <table className="min-w-full divide-y divide-gray-200 dark:divide-gray-700">
        <thead className="bg-gray-50 dark:bg-gray-700">
          <tr>
            <th className={`${thBase} w-10`}>
              <input
                type="checkbox"
                checked={allSelected}
                disabled={selectable.length === 0}
                onChange={(e) => toggleAll(e.target.checked)}
                aria-label="Select all terminable instances"
                className="rounded border-gray-300 dark:border-gray-600 text-blue-600 focus:ring-blue-500"
              />
            </th>
            <th className={thSortable} onClick={() => requestSort('instance_id')}>
              Instance ID{getSortIndicator('instance_id')}
            </th>
            <th className={thSortable} onClick={() => requestSort('instance_type')}>
              Type{getSortIndicator('instance_type')}
            </th>
            <th className={thSortable} onClick={() => requestSort('pool')}>
              Pool{getSortIndicator('pool')}
            </th>
            <th className={thSortable} onClick={() => requestSort('state')}>
              State{getSortIndicator('state')}
            </th>
            <th className={thBase}>
              Status
            </th>
            <th className={thSortable} onClick={() => requestSort('ami')}>
              AMI{getSortIndicator('ami')}
            </th>
            <th className={thBase}>
              Private IP
            </th>
            <th className={thSortable} onClick={() => requestSort('launch_time')}>
              Launch Time{getSortIndicator('launch_time')}
            </th>
            <th className={`${thBase} text-right`}>
              Actions
            </th>
          </tr>
        </thead>
        <tbody className="bg-white dark:bg-gray-800 divide-y divide-gray-200 dark:divide-gray-700">
          {sortedData.map((inst) => (
            <tr key={inst.instance_id} className="hover:bg-gray-50 dark:hover:bg-gray-700">
              <td className="px-4 py-3 whitespace-nowrap">
                <input
                  type="checkbox"
                  checked={selected.has(inst.instance_id)}
                  disabled={!isTerminable(inst)}
                  onChange={(e) => toggleOne(inst.instance_id, e.target.checked)}
                  aria-label={`Select ${inst.instance_id}`}
                  className="rounded border-gray-300 dark:border-gray-600 text-blue-600 focus:ring-blue-500 disabled:opacity-40"
                />
              </td>
              <td className="px-4 py-3 whitespace-nowrap">
                <a
                  href={`/admin/instances/detail/?id=${encodeURIComponent(inst.instance_id)}`}
                  className="font-mono text-sm text-blue-600 dark:text-blue-400 hover:underline"
                >
                  {inst.instance_id}
                </a>
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm text-gray-500 dark:text-gray-400 font-mono">
                {inst.instance_type}
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm text-gray-500 dark:text-gray-400">
                {inst.pool || '-'}
              </td>
              <td className="px-4 py-3 whitespace-nowrap">
                <StateBadge state={inst.state} />
              </td>
              <td className="px-4 py-3 whitespace-nowrap">
                <div className="flex gap-1">
                  {inst.spot && (
                    <span className="inline-flex items-center px-1.5 py-0.5 rounded text-xs font-medium bg-orange-100 dark:bg-orange-900/50 text-orange-700 dark:text-orange-300">
                      Spot
                    </span>
                  )}
                  {inst.busy_unknown ? <span className="text-amber-700 dark:text-amber-400">Unknown</span> : inst.busy ? (
                    <span className="inline-flex items-center px-1.5 py-0.5 rounded text-xs font-medium bg-yellow-100 dark:bg-yellow-900/50 text-yellow-700 dark:text-yellow-300">
                      Busy
                    </span>
                  ) : inst.state === 'running' ? (
                    <span className="inline-flex items-center px-1.5 py-0.5 rounded text-xs font-medium bg-green-100 dark:bg-green-900/50 text-green-700 dark:text-green-300">
                      Idle
                    </span>
                  ) : null}
                </div>
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm">
                <AMICell instance={inst} />
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm text-gray-500 dark:text-gray-400 font-mono">
                {inst.private_ip || '-'}
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm text-gray-500 dark:text-gray-400">
                {formatTime(inst.launch_time)}
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-right text-sm font-medium">
                <TerminateInstanceButton
                  instanceId={inst.instance_id}
                  pool={inst.pool}
                  busy={inst.busy}
                  state={inst.state}
                  onTerminated={onTerminated}
                />
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

interface StateBadgeProps {
  state: string;
}

function StateBadge({ state }: StateBadgeProps) {
  const stateStyles: Record<string, string> = {
    pending: 'bg-blue-100 dark:bg-blue-900/50 text-blue-800 dark:text-blue-300',
    running: 'bg-green-100 dark:bg-green-900/50 text-green-800 dark:text-green-300',
    stopping: 'bg-yellow-100 dark:bg-yellow-900/50 text-yellow-800 dark:text-yellow-300',
    stopped: 'bg-gray-100 dark:bg-gray-700 text-gray-800 dark:text-gray-300',
    'shutting-down': 'bg-red-100 dark:bg-red-900/50 text-red-800 dark:text-red-300',
    terminated: 'bg-red-100 dark:bg-red-900/50 text-red-800 dark:text-red-300',
  };

  const style = stateStyles[state?.toLowerCase() || ''] || 'bg-gray-100 dark:bg-gray-700 text-gray-800 dark:text-gray-300';

  return (
    <span className={`inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium ${style}`}>
      {state}
    </span>
  );
}

function formatTime(isoString?: string): string {
  if (!isoString) return '-';
  const date = new Date(isoString);
  const now = new Date();
  const diffMs = now.getTime() - date.getTime();
  const diffMins = Math.floor(diffMs / 60000);

  if (diffMins < 1) return 'just now';
  if (diffMins < 60) return `${diffMins}m ago`;

  const diffHours = Math.floor(diffMins / 60);
  if (diffHours < 24) return `${diffHours}h ago`;

  const diffDays = Math.floor(diffHours / 24);
  if (diffDays < 7) return `${diffDays}d ago`;

  return date.toLocaleDateString();
}

// An AMI id is 21 characters of noise; the last six identify it well enough to
// compare rows at a glance, and the title carries the whole thing.
function AMICell({ instance }: { instance: Instance }) {
  if (!instance.image_id) {
    return <span className="text-gray-400 dark:text-gray-500">-</span>;
  }
  const short = instance.image_id.slice(-6);
  return (
    <span
      className="font-mono text-gray-500 dark:text-gray-400"
      title={`${instance.image_id}${instance.architecture ? ` (${instance.architecture})` : ''}`}
    >
      {short}
      {instance.ami_stale && (
        <span className="ml-2 inline-flex items-center px-1.5 py-0.5 rounded text-xs font-medium bg-amber-100 dark:bg-amber-900/50 text-amber-700 dark:text-amber-300">
          stale
        </span>
      )}
    </span>
  );
}
