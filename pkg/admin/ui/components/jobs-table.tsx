'use client';

import { Job } from '@/lib/types';
import JobActions from '@/components/job-actions';

interface JobsTableProps {
  jobs: Job[];
  traceURL?: string;
  onActed: () => void;
  sort: { field: string; direction: string };
  onSort: (field: string) => void;
}

export default function JobsTable({
  jobs,
  traceURL,
  onActed,
  sort,
  onSort,
}: JobsTableProps) {
  const requestSort = onSort;
  const getSortIndicator = (field: string) =>
    sort.field === field ? (sort.direction === 'asc' ? ' ▲' : ' ▼') : '';
  const thBase =
    'px-4 py-3 text-left text-xs font-medium text-gray-500 dark:text-gray-400 uppercase tracking-wider';
  const thSortable = `${thBase} cursor-pointer select-none hover:text-gray-700 dark:hover:text-gray-300`;

  return (
    <div className="bg-white dark:bg-gray-800 shadow rounded-lg overflow-x-auto">
      <table className="min-w-full divide-y divide-gray-200 dark:divide-gray-700">
        <thead className="bg-gray-50 dark:bg-gray-700">
          <tr>
            <th
              className={thSortable}
              aria-sort={
                sort.field === 'job_id'
                  ? sort.direction === 'asc'
                    ? 'ascending'
                    : 'descending'
                  : 'none'
              }
            >
              <button onClick={() => requestSort('job_id')}>
                {' '}
                Job ID{getSortIndicator('job_id')}
              </button>
            </th>
            <th
              className={thSortable}
              aria-sort={
                sort.field === 'repo'
                  ? sort.direction === 'asc'
                    ? 'ascending'
                    : 'descending'
                  : 'none'
              }
            >
              <button onClick={() => requestSort('repo')}>
                {' '}
                Repository{getSortIndicator('repo')}
              </button>
            </th>
            <th
              className={thSortable}
              aria-sort={
                sort.field === 'status'
                  ? sort.direction === 'asc'
                    ? 'ascending'
                    : 'descending'
                  : 'none'
              }
            >
              <button onClick={() => requestSort('status')}>
                {' '}
                Status{getSortIndicator('status')}
              </button>
            </th>
            <th className={thBase}>Instance</th>
            <th
              className={thSortable}
              aria-sort={
                sort.field === 'pool'
                  ? sort.direction === 'asc'
                    ? 'ascending'
                    : 'descending'
                  : 'none'
              }
            >
              <button onClick={() => requestSort('pool')}>
                {' '}
                Pool{getSortIndicator('pool')}
              </button>
            </th>
            <th className={thBase}>Type</th>
            <th
              className={thSortable}
              aria-sort={
                sort.field === 'duration'
                  ? sort.direction === 'asc'
                    ? 'ascending'
                    : 'descending'
                  : 'none'
              }
            >
              <button onClick={() => requestSort('duration')}>
                {' '}
                Duration{getSortIndicator('duration')}
              </button>
            </th>
            <th
              className={thSortable}
              aria-sort={
                sort.field === 'created_at'
                  ? sort.direction === 'asc'
                    ? 'ascending'
                    : 'descending'
                  : 'none'
              }
            >
              <button onClick={() => requestSort('created_at')}>
                {' '}
                Created{getSortIndicator('created_at')}
              </button>
            </th>
            {traceURL && <th className={thBase}>Trace</th>}
            <th className={`${thBase} text-right`}>Actions</th>
          </tr>
        </thead>
        <tbody className="bg-white dark:bg-gray-800 divide-y divide-gray-200 dark:divide-gray-700">
          {jobs.map((job) => (
            <tr
              key={job.job_id}
              className="hover:bg-gray-50 dark:hover:bg-gray-700"
            >
              <td className="px-4 py-3 whitespace-nowrap">
                <a
                  href={`/admin/jobs/detail/?id=${job.job_id}`}
                  className="font-mono text-sm text-blue-600 dark:text-blue-400"
                  onClick={(event) => event.stopPropagation()}
                >
                  {job.job_id}
                </a>
                {job.run_id && (
                  <span className="ml-2 text-xs text-gray-400 dark:text-gray-500">
                    #{job.run_id}
                  </span>
                )}
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm text-gray-500 dark:text-gray-400 max-w-xs truncate">
                {job.repo || '-'}
              </td>
              <td className="px-4 py-3 whitespace-nowrap">
                <StatusBadge status={job.status} exitCode={job.exit_code} />
              </td>
              <td className="px-4 py-3 whitespace-nowrap">
                <div className="text-sm">
                  <span className="font-mono text-gray-700 dark:text-gray-300">
                    {job.instance_id ? job.instance_id.slice(-12) : '-'}
                  </span>
                  <div className="flex gap-1 mt-0.5">
                    {job.spot && (
                      <span className="inline-flex items-center px-1.5 py-0.5 rounded text-xs font-medium bg-orange-100 dark:bg-orange-900/50 text-orange-700 dark:text-orange-300">
                        Spot
                      </span>
                    )}
                    {job.warm_pool_hit && (
                      <span className="inline-flex items-center px-1.5 py-0.5 rounded text-xs font-medium bg-green-100 dark:bg-green-900/50 text-green-700 dark:text-green-300">
                        Warm
                      </span>
                    )}
                  </div>
                </div>
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm text-gray-500 dark:text-gray-400">
                {job.pool || '-'}
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm text-gray-500 dark:text-gray-400 font-mono">
                {job.instance_type || '-'}
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm text-gray-500 dark:text-gray-400">
                <JobDuration job={job} />
              </td>
              <td className="px-4 py-3 whitespace-nowrap text-sm text-gray-500 dark:text-gray-400">
                {formatTime(job.created_at)}
              </td>
              {traceURL && (
                <td className="px-4 py-3 whitespace-nowrap text-sm">
                  {job.trace_id ? (
                    <a
                      href={`${traceURL}${job.trace_id}`}
                      target="_blank"
                      rel="noopener noreferrer"
                      onClick={(e) => e.stopPropagation()}
                      className="text-blue-600 dark:text-blue-400 hover:text-blue-800 dark:hover:text-blue-300"
                      title={job.trace_id}
                    >
                      <svg
                        xmlns="http://www.w3.org/2000/svg"
                        className="h-4 w-4 inline"
                        fill="none"
                        viewBox="0 0 24 24"
                        stroke="currentColor"
                        strokeWidth={2}
                      >
                        <path
                          strokeLinecap="round"
                          strokeLinejoin="round"
                          d="M13.828 10.172a4 4 0 00-5.656 0l-4 4a4 4 0 105.656 5.656l1.102-1.101m-.758-4.899a4 4 0 005.656 0l4-4a4 4 0 00-5.656-5.656l-1.1 1.1"
                        />
                      </svg>
                    </a>
                  ) : (
                    <span className="text-gray-300 dark:text-gray-600">-</span>
                  )}
                </td>
              )}
              <td
                className="px-4 py-3 whitespace-nowrap text-right text-sm font-medium"
                onClick={(e) => e.stopPropagation()}
              >
                <JobActions
                  jobId={job.job_id}
                  status={job.status}
                  instanceId={job.instance_id}
                  createdAt={job.created_at}
                  onActed={onActed}
                />
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

// Elapsed time on an unfinished row is the only figure that makes a hang
// visible in this table; duration_seconds stays blank until completion.
export function JobDuration({ job }: { job: Job }) {
  if (job.duration_seconds) {
    return <>{formatDuration(job.duration_seconds)}</>;
  }
  if (!job.elapsed_seconds) {
    return <>-</>;
  }
  return (
    <span
      className={
        job.stalled
          ? 'text-amber-600 dark:text-amber-400 font-medium'
          : undefined
      }
    >
      {formatDuration(job.elapsed_seconds)}
      {job.stalled && <span className="ml-1 text-xs opacity-75">stalled</span>}
    </span>
  );
}

interface StatusBadgeProps {
  status: string;
  exitCode?: number;
}

function StatusBadge({ status, exitCode }: StatusBadgeProps) {
  const statusStyles: Record<string, string> = {
    pending: 'bg-gray-100 dark:bg-gray-700 text-gray-800 dark:text-gray-300',
    queued: 'bg-blue-100 dark:bg-blue-900/50 text-blue-800 dark:text-blue-300',
    running:
      'bg-yellow-100 dark:bg-yellow-900/50 text-yellow-800 dark:text-yellow-300',
    completed:
      'bg-green-100 dark:bg-green-900/50 text-green-800 dark:text-green-300',
    failed: 'bg-red-100 dark:bg-red-900/50 text-red-800 dark:text-red-300',
    terminated: 'bg-red-100 dark:bg-red-900/50 text-red-800 dark:text-red-300',
    requeued:
      'bg-orange-100 dark:bg-orange-900/50 text-orange-800 dark:text-orange-300',
  };

  const style =
    statusStyles[status?.toLowerCase() || ''] ||
    'bg-gray-100 dark:bg-gray-700 text-gray-800 dark:text-gray-300';

  return (
    <span
      className={`inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium ${style}`}
    >
      {status}
      {exitCode !== undefined && exitCode !== 0 && (
        <span className="ml-1 opacity-75">({exitCode})</span>
      )}
    </span>
  );
}

function formatDuration(seconds?: number): string {
  if (!seconds) return '-';
  if (seconds < 60) return `${seconds}s`;
  const mins = Math.floor(seconds / 60);
  const secs = seconds % 60;
  if (mins < 60) return `${mins}m ${secs}s`;
  const hours = Math.floor(mins / 60);
  const remainingMins = mins % 60;
  return `${hours}h ${remainingMins}m`;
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

  return date.toLocaleDateString();
}
