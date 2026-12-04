'use client';

import { useCallback, useEffect, useState } from 'react';
import { apiFetch, responseError } from '@/lib/api';
import { useLatestRequest } from '@/hooks/use-latest-request';
import { useAutoRefresh } from '@/hooks/use-auto-refresh';

export interface UsageSample {
  at: string;
  active_jobs: number;
  allocated_vcpu: number;
  provisioned_vcpu: number;
  partial: boolean;
}
type UsageField = 'allocated_vcpu' | 'active_jobs';
interface UsageHistory {
  from: string;
  until: string;
  current: UsageSample | null;
  samples: UsageSample[];
}

function observed(sample: UsageSample, field: UsageField) {
  return field === 'active_jobs' || !sample.partial;
}

function observedPeak(samples: UsageSample[] | undefined, field: UsageField) {
  const values = (samples ?? [])
    .filter((sample) => observed(sample, field))
    .map((sample) => sample[field]);
  return values.length ? Math.max(...values) : null;
}

export default function UsagePanel() {
  const [range, setRange] = useState('24h');
  const [data, setData] = useState<UsageHistory | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const { begin } = useLatestRequest();
  const refresh = useCallback(async () => {
    const request = begin();
    setLoading(true);
    try {
      const res = await apiFetch(`/api/metrics/usage?range=${range}`, {
        signal: request.signal,
      });
      if (!res.ok) throw await responseError(res);
      const value = await res.json();
      if (request.current()) {
        setData(value);
        setError(null);
      }
    } catch (err) {
      if (request.current())
        setError(err instanceof Error ? err.message : 'Usage unavailable');
    } finally {
      if (request.current()) setLoading(false);
    }
  }, [begin, range]);
  useEffect(() => {
    void refresh();
  }, [refresh]);
  useAutoRefresh(refresh, 60000);
  const current = error ? null : data?.current;
  const maxCPU = observedPeak(data?.samples, 'allocated_vcpu');
  const maxJobs = observedPeak(data?.samples, 'active_jobs');
  return (
    <section className="usage-panel" aria-label="Usage over time">
      <div className="flex flex-wrap items-center justify-between gap-3 mb-6">
        <p className="text-sm text-gray-500 dark:text-gray-400">
          Fleet activity
        </p>
        <div className="flex gap-2">
          <select
            aria-label="Usage period"
            value={range}
            onChange={(e) => {
              setData(null);
              setRange(e.target.value);
            }}
            className="control-input"
          >
            <option value="1h">Last hour</option>
            <option value="24h">Last 24 hours</option>
            <option value="7d">Last 7 days</option>
          </select>
          <button
            className="control-button"
            onClick={refresh}
            disabled={loading}
            aria-label="Refresh usage"
          >
            ↻
          </button>
        </div>
      </div>
      {error && (
        <div role="alert" className="notice-error">
          {error}.{' '}
          <button className="underline" onClick={refresh}>
            Retry
          </button>
        </div>
      )}
      <div className="grid grid-cols-2 gap-4 mb-6">
        <UsageStat
          label="Allocated vCPUs"
          value={
            current && observed(current, 'allocated_vcpu')
              ? current.allocated_vcpu
              : undefined
          }
          peak={maxCPU}
        />
        <UsageStat
          label="Active jobs"
          value={current?.active_jobs}
          peak={maxJobs}
        />
      </div>
      {loading && !data ? (
        <p role="status" className="py-12 text-center text-gray-500">
          Loading usage…
        </p>
      ) : data && data.samples.length === 0 ? (
        <div className="surface p-10 text-center">
          <h3 className="font-medium">No samples yet</h3>
          <p className="mt-2 text-sm text-gray-500">
            History starts when the sampler records its first minute. Missing
            history is not zero usage.
          </p>
        </div>
      ) : data ? (
        <>
          {!current && (
            <p
              role="status"
              className="mb-4 text-sm text-amber-700 dark:text-amber-400"
            >
              Current usage unavailable. Historical samples are shown below.
            </p>
          )}
          <UsageChart
            data={data}
            field="allocated_vcpu"
            label="Allocated vCPUs"
            color="#5778f6"
          />
          <UsageChart
            data={data}
            field="active_jobs"
            label="Active jobs"
            color="#10b99d"
          />
        </>
      ) : null}
      <p className="mt-5 text-xs leading-relaxed text-gray-500 dark:text-gray-400">
        Sampled every minute. Active jobs are running job records matched to
        running EC2 instances. Allocated vCPUs are those instances’ capacity,
        not CPU utilization. Gaps indicate missing or incomplete samples. Times
        use your browser’s time zone.
      </p>
      {data?.samples.length ? (
        <p className="mt-2 text-xs text-gray-500">
          Last sample:{' '}
          {new Date(data.samples[data.samples.length - 1].at).toLocaleString()}
        </p>
      ) : null}
    </section>
  );
}

function UsageStat({
  label,
  value,
  peak,
}: {
  label: string;
  value?: number;
  peak: number | null;
}) {
  return (
    <div className="surface relative px-3 pb-6 pt-10 text-center">
      <span className="absolute right-3 top-3 rounded border border-gray-200 dark:border-gray-700 px-2 py-0.5 text-[10px] text-gray-500">
        Peak {peak ?? '—'}
      </span>
      <div className="font-mono text-4xl sm:text-5xl tracking-tight tabular-nums">
        {value ?? '—'}
      </div>
      <div className="mt-3 text-[10px] sm:text-xs uppercase tracking-widest text-gray-500 dark:text-gray-400">
        {label}
      </div>
    </div>
  );
}

function UsageChart({
  data,
  field,
  label,
  color,
}: {
  data: UsageHistory;
  field: UsageField;
  label: string;
  color: string;
}) {
  const [hover, setHover] = useState<UsageSample | null>(null);
  const start = Date.parse(data.from),
    end = Date.parse(data.until);
  const complete = (p: UsageSample) => observed(p, field);
  const observedMax = observedPeak(data.samples, field);
  const peak = Math.max(1, observedMax ?? 0);
  const x = (p: UsageSample) =>
    40 + ((Date.parse(p.at) - start) / (end - start)) * 600;
  const y = (p: UsageSample) => 190 - (p[field] / peak) * 160;
  const path = data.samples
    .map((p, index) => {
      if (!complete(p)) return '';
      const prior = data.samples[index - 1];
      const previous = prior && complete(prior) ? Date.parse(prior.at) : 0;
      const at = Date.parse(p.at);
      const command = !previous || at - previous > 90000 ? 'M' : 'L';
      return `${command}${x(p).toFixed(1)},${y(p).toFixed(1)}`;
    })
    .join(' ');
  return (
    <figure className="surface p-4 sm:p-5 mb-5">
      <figcaption className="flex justify-between gap-2 mb-2 text-xs text-gray-500 dark:text-gray-400">
        <span className="uppercase tracking-widest">{label}</span>
        <span>
          {hover
            ? `${new Date(hover.at).toLocaleTimeString()} · ${hover[field]}`
            : 'Hover to inspect'}
        </span>
      </figcaption>
      <svg
        viewBox="0 0 660 225"
        className="w-full overflow-visible"
        role="img"
        aria-label={`${label} over time. Observed peak ${observedMax ?? 'unavailable'}.`}
        onPointerLeave={() => setHover(null)}
        onPointerMove={(event) => {
          const box = event.currentTarget.getBoundingClientRect();
          const at =
            start +
            ((((event.clientX - box.left) / box.width) * 660 - 40) / 600) *
              (end - start);
          let lo = 0,
            hi = data.samples.length;
          while (lo < hi) {
            const mid = (lo + hi) >>> 1;
            if (Date.parse(data.samples[mid].at) < at) lo = mid + 1;
            else hi = mid;
          }
          const next = data.samples[lo],
            prev = data.samples[lo - 1];
          const nearest = !next
            ? prev
            : !prev
              ? next
              : Math.abs(Date.parse(prev.at) - at) <
                  Math.abs(Date.parse(next.at) - at)
                ? prev
                : next;
          setHover(
            nearest &&
              complete(nearest) &&
              Math.abs(Date.parse(nearest.at) - at) < 90000
              ? nearest
              : null,
          );
        }}
      >
        {[0, 0.5, 1].map((ratio) => (
          <g key={ratio}>
            <line
              x1="40"
              x2="640"
              y1={190 - ratio * 160}
              y2={190 - ratio * 160}
              stroke="currentColor"
              strokeDasharray="2 3"
              className="text-gray-200 dark:text-gray-700"
            />
            <text
              x="32"
              y={194 - ratio * 160}
              textAnchor="end"
              fill="currentColor"
              className="text-gray-400"
              fontSize="10"
            >
              {Math.round(peak * ratio)}
            </text>
          </g>
        ))}
        <path d={path} stroke={color} strokeWidth="1.5" fill="none" />
        {data.samples
          .filter(
            (point, index) =>
              complete(point) &&
              (!data.samples[index - 1] ||
                !complete(data.samples[index - 1]) ||
                Date.parse(point.at) - Date.parse(data.samples[index - 1].at) >
                  90000) &&
              (!data.samples[index + 1] ||
                !complete(data.samples[index + 1]) ||
                Date.parse(data.samples[index + 1].at) - Date.parse(point.at) >
                  90000),
          )
          .map((point) => (
            <circle
              key={point.at}
              cx={x(point)}
              cy={y(point)}
              r="2"
              fill={color}
            />
          ))}
        {hover && <circle cx={x(hover)} cy={y(hover)} r="4" fill={color} />}
        {[0, 0.25, 0.5, 0.75, 1].map((ratio) => (
          <text
            key={ratio}
            x={40 + 600 * ratio}
            y="216"
            textAnchor={ratio === 0 ? 'start' : ratio === 1 ? 'end' : 'middle'}
            fill="currentColor"
            className="text-gray-400"
            fontSize="10"
          >
            {new Date(start + (end - start) * ratio).toLocaleString(
              undefined,
              end - start > 86400000
                ? { month: 'short', day: 'numeric' }
                : { hour: '2-digit', minute: '2-digit' },
            )}
          </text>
        ))}
      </svg>
    </figure>
  );
}
