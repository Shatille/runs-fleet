import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import CostPage from './cost/page';
import AuditPage from './audit/page';

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it('shows pool costs when the independent summary request fails', async () => {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string) => {
      if (url.endsWith('/by-pool'))
        return Response.json({
          pools: [
            {
              pool: 'test-pool',
              job_count: 1,
              total_minutes: 1,
              total_cost: 1,
              cost_per_minute: 1,
              spot_percent: 0,
            },
          ],
        });
      return Response.json({ error: 'Unavailable' }, { status: 503 });
    }),
  );
  render(<CostPage />);
  expect(await screen.findByText('test-pool')).toBeTruthy();
  expect(screen.getByText(/summary: Unavailable/)).toBeTruthy();
});

it('disables next on an exactly full final audit page', async () => {
  const entries = Array.from({ length: 50 }, (_, i) => ({
    id: String(i),
    timestamp: '2026-12-01T10:00:00Z',
    user: 'operator',
    action: 'pool.update',
    result: 'success',
  }));
  vi.stubGlobal(
    'fetch',
    vi.fn(async () => Response.json({ entries })),
  );
  render(<AuditPage />);
  const next = await screen.findByRole('button', { name: 'Next' });
  expect((next as HTMLButtonElement).disabled).toBe(true);
});
