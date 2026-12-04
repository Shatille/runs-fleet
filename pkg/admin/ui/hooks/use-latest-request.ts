import { useCallback, useEffect, useRef, useState } from 'react';

export function useLatestRequest() {
  const active = useRef<AbortController | null>(null);
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null);
  useEffect(
    () => () => {
      active.current?.abort();
    },
    [],
  );
  const begin = useCallback(() => {
    active.current?.abort();
    const controller = new AbortController();
    active.current = controller;
    const current = () =>
      active.current === controller && !controller.signal.aborted;
    return {
      signal: controller.signal,
      current,
      finish: () => {
        if (current()) setLastUpdated(new Date());
      },
    };
  }, []);
  return { begin, lastUpdated };
}
