import { act, renderHook } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { useAutoRefresh } from './use-auto-refresh';

afterEach(() => vi.useRealTimers());
it('awaits slow refreshes and stops timers on unmount', async () => {
  vi.useFakeTimers();
  let complete!: () => void;
  const callback = vi.fn(
    () =>
      new Promise<void>((resolve) => {
        complete = resolve;
      }),
  );
  const { result, unmount } = renderHook(() => useAutoRefresh(callback, 1000));
  await act(async () => {
    vi.advanceTimersByTime(3000);
  });
  expect(callback).toHaveBeenCalledTimes(1);
  expect(result.current.isRefreshing).toBe(true);
  await act(async () => complete());
  expect(result.current.isRefreshing).toBe(false);
  unmount();
  await act(async () => vi.advanceTimersByTime(5000));
  expect(callback).toHaveBeenCalledTimes(1);
});
