import { afterEach, expect, it, vi } from 'vitest';
import { apiFetch, loginDestination } from './api';

afterEach(() => vi.unstubAllGlobals());
it('preserves the caller cancellation signal', async () => {
  const controller = new AbortController();
  let signal: AbortSignal | undefined;
  vi.stubGlobal(
    'fetch',
    vi.fn((_url, options) => {
      signal = options.signal;
      return Promise.resolve(new Response('{}'));
    }),
  );
  await apiFetch('/api/jobs', { signal: controller.signal });
  controller.abort();
  expect(signal?.aborted).toBe(true);
});
it('keeps detail identifiers through login', () => {
  expect(
    loginDestination('/api/auth/login', '/admin/jobs/detail/', '?id=42'),
  ).toBe('/api/auth/login?redirect=%2Fadmin%2Fjobs%2Fdetail%2F%3Fid%3D42');
});
