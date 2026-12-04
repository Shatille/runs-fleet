'use client';

import { useEffect, useState, useCallback } from 'react';
import { CardSkeleton } from '@/components/skeleton';
import { QueueStatus } from '@/lib/types';
import { apiFetch, responseError } from '@/lib/api';
import { useLatestRequest } from '@/hooks/use-latest-request';
import { RefreshStatus } from '@/components/refresh-status';
import { useAutoRefresh } from '@/hooks/use-auto-refresh';

export default function QueuesPage() {
  const [queues, setQueues] = useState<QueueStatus[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  const { begin, lastUpdated } = useLatestRequest();
  const fetchQueues = useCallback(async () => {
    const request = begin();
    try {
      setLoading(true);
      const res = await apiFetch('/api/queues', { signal: request.signal });
      if (!res.ok) {
        throw await responseError(res);
      }
      const data = await res.json();
      if (!request.current()) return;
      setQueues(data.queues || []);
      setError(data.unavailable?.length ? `Queues unavailable: ${data.unavailable.join(', ')}` : null);
      request.finish();
    } catch (err) {
      if (!request.current()) return;
      setError(err instanceof Error ? err.message : 'Failed to load queues');
    } finally {
      if (request.current()) setLoading(false);
    }
  }, [begin, ]);

  useAutoRefresh(fetchQueues, 10000);

  useEffect(() => {
    fetchQueues();
  }, [fetchQueues]);

  if (error && queues.length === 0) {
    return (
      <div className="bg-red-50 dark:bg-red-900/30 border border-red-200 dark:border-red-800 rounded-md p-4">
        <p className="text-red-800 dark:text-red-300">{error}</p>
        <button
          onClick={fetchQueues}
          className="mt-2 text-red-600 dark:text-red-400 underline hover:no-underline"
        >
          Retry
        </button>
      </div>
    );
  }

  return (
    <div>
      <div className="flex justify-between items-center mb-6">
        <h1 className="text-2xl font-bold text-gray-900 dark:text-gray-100">Queue Status</h1>
        <button
          onClick={fetchQueues}
          disabled={loading}
          className="bg-gray-100 dark:bg-gray-700 text-gray-700 dark:text-gray-300 px-4 py-2 rounded-md hover:bg-gray-200 dark:hover:bg-gray-600 transition-colors disabled:opacity-50"
        >
          {loading ? 'Loading...' : 'Refresh'}
        </button>
      </div>

      <RefreshStatus at={lastUpdated} loading={loading} />

      {error && (
        <div className="mb-4 bg-red-50 dark:bg-red-900/30 border border-red-200 dark:border-red-800 rounded-md p-3 text-sm text-red-800 dark:text-red-300">
          Refresh failed: {error}
        </div>
      )}

      {loading && queues.length === 0 ? (
        <CardSkeleton count={5} />
      ) : queues.length === 0 ? (
        <div className="text-center py-12 bg-white dark:bg-gray-800 rounded-lg border dark:border-gray-700">
          <p className="text-gray-500 dark:text-gray-400">No queues configured.</p>
        </div>
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
          {queues.map((queue) => (
            <QueueCard key={queue.name} queue={queue} />
          ))}
        </div>
      )}
    </div>
  );
}

interface QueueCardProps {
  queue: QueueStatus;
}

function QueueCard({ queue }: QueueCardProps) {
  const totalMessages = queue.messages_visible + queue.messages_in_flight + queue.messages_delayed;
  const hasMessages = totalMessages > 0 || (queue.dlq_messages ?? 0) > 0;

  return (
    <div className={`bg-white dark:bg-gray-800 rounded-lg shadow p-6 ${hasMessages ? 'ring-2 ring-yellow-200 dark:ring-yellow-700' : ''}`}>
      <div className="flex items-center justify-between mb-4">
        <a
          href={`/admin/queues/detail/?name=${encodeURIComponent(queue.name)}`}
          className="text-lg font-semibold text-blue-600 dark:text-blue-400 hover:underline capitalize"
        >
          {queue.name}
        </a>
        {(queue.dlq_messages ?? 0) > 0 && (
          <span className="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium bg-red-100 dark:bg-red-900/50 text-red-800 dark:text-red-300">
            {queue.dlq_messages} in DLQ
          </span>
        )}
      </div>

      <div className="space-y-3">
        <StatRow
          label="Visible"
          value={queue.messages_visible}
          description="Messages available for processing"
          highlight={queue.messages_visible > 0}
        />
        <StatRow
          label="In Flight"
          value={queue.messages_in_flight}
          description="Messages being processed"
          highlight={queue.messages_in_flight > 0}
        />
        <StatRow
          label="Delayed"
          value={queue.messages_delayed}
          description="Messages waiting for delay to expire"
        />
      </div>

      <div className="mt-4 pt-4 border-t dark:border-gray-700">
        <div className="text-xs text-gray-400 dark:text-gray-500 truncate" title={queue.url}>
          {queue.url.replace(/https:\/\/sqs\.[^/]+\//, '')}
        </div>
      </div>
    </div>
  );
}

interface StatRowProps {
  label: string;
  value: number;
  description: string;
  highlight?: boolean;
}

function StatRow({ label, value, description, highlight }: StatRowProps) {
  return (
    <div className="flex justify-between items-center">
      <div>
        <span className={`text-sm font-medium ${highlight ? 'text-yellow-700 dark:text-yellow-400' : 'text-gray-700 dark:text-gray-300'}`}>
          {label}
        </span>
        <span className="hidden sm:inline text-xs text-gray-400 dark:text-gray-500 ml-2">{description}</span>
      </div>
      <span className={`text-lg font-bold ${highlight ? 'text-yellow-600 dark:text-yellow-400' : 'text-gray-900 dark:text-gray-100'}`}>
        {value}
      </span>
    </div>
  );
}
