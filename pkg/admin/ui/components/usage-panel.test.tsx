import { render, screen, cleanup } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import UsagePanel from './usage-panel';

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
it('shows unavailable usage rather than zero before samples exist', async () => {
  vi.stubGlobal(
    'fetch',
    vi.fn(() =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            from: '2026-12-03T12:00:00Z',
            until: '2026-12-04T12:00:00Z',
            interval_seconds: 60,
            current: null,
            samples: [],
          }),
        ),
      ),
    ),
  );
  render(<UsagePanel />);
  expect(await screen.findByText('No samples yet')).toBeTruthy();
  expect(screen.getAllByText('—').length).toBeGreaterThanOrEqual(2);
});
it('labels allocated capacity and shows measured values', async () => {
  const sample = {
    at: '2026-12-04T12:00:00Z',
    active_jobs: 3,
    allocated_vcpu: 12,
    provisioned_vcpu: 20,
    partial: false,
  };
  vi.stubGlobal(
    'fetch',
    vi.fn(() =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            from: '2026-12-03T12:00:00Z',
            until: sample.at,
            interval_seconds: 60,
            current: sample,
            samples: [sample],
          }),
        ),
      ),
    ),
  );
  render(<UsagePanel />);
  expect(await screen.findByText('12', { selector: 'div' })).toBeTruthy();
  expect(screen.getByText('Allocated vCPUs', { selector: 'div' })).toBeTruthy();
  expect(screen.getByText('3', { selector: 'div' })).toBeTruthy();
});
it('renders isolated observations without connecting gaps', async () => {
  const samples = ['2026-12-04T10:00:00Z', '2026-12-04T12:00:00Z'].map(
    (at) => ({ at, active_jobs: 3, allocated_vcpu: 12, partial: false }),
  );
  vi.stubGlobal(
    'fetch',
    vi.fn(() =>
      Promise.resolve(
        new Response(
          JSON.stringify({
            from: '2026-12-03T12:00:00Z',
            until: samples[1].at,
            interval_seconds: 60,
            current: samples[1],
            samples,
          }),
        ),
      ),
    ),
  );
  render(<UsagePanel />);
  await screen.findByText('12', { selector: 'div' });
  const charts = screen.getAllByRole('img');
  expect(charts[0].querySelectorAll('circle')).toHaveLength(2);
  expect(charts[0].querySelector('path')?.getAttribute('d')).not.toContain('L');
});

it('keeps measured jobs visible when CPU capacity is incomplete', async () => {
  const sample = {
    at: '2026-12-04T12:00:00Z',
    partial: true,
    active_jobs: 7,
    allocated_vcpu: 3,
  };
  vi.stubGlobal(
    'fetch',
    vi.fn(async () =>
      Response.json({
        from: '2026-12-04T11:00:00Z',
        until: sample.at,
        current: sample,
        samples: [sample],
      }),
    ),
  );
  render(<UsagePanel />);
  await screen.findByRole('img', {
    name: /Active jobs over time. Observed peak 7/,
  });
  expect(screen.getByText('Peak 7')).toBeTruthy();
  expect(screen.queryByText('3', { selector: 'div' })).toBeNull();
});
