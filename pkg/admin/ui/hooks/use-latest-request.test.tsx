import { act, renderHook } from '@testing-library/react';
import { expect, it } from 'vitest';
import { useLatestRequest } from './use-latest-request';

it('invalidates earlier responses and cancels work on unmount', () => {
  const { result, unmount } = renderHook(() => useLatestRequest());
  const first = result.current.begin();
  const second = result.current.begin();
  expect(first.signal.aborted).toBe(true);
  expect(first.current()).toBe(false);
  expect(second.current()).toBe(true);
  act(() => first.finish());
  expect(result.current.lastUpdated).toBe(null);
  act(() => second.finish());
  expect(result.current.lastUpdated).toBeInstanceOf(Date);
  unmount();
  expect(second.signal.aborted).toBe(true);
  expect(second.current()).toBe(false);
});
