import { useEffect, useState, useRef } from 'react';

export function useAutoRefresh(
  callback: () => void | Promise<unknown>,
  intervalMs: number,
) {
  const [isRefreshing, setIsRefreshing] = useState(false);
  const callbackRef = useRef(callback);
  callbackRef.current = callback;
  useEffect(() => {
    let active = true;
    let inFlight = false;
    const tick = async () => {
      if (document.hidden || inFlight) return;
      inFlight = true;
      setIsRefreshing(true);
      try {
        await callbackRef.current();
      } finally {
        inFlight = false;
        if (active) setIsRefreshing(false);
      }
    };
    const interval = setInterval(tick, intervalMs);
    const handleVisibility = () => {
      if (!document.hidden) void tick();
    };
    document.addEventListener('visibilitychange', handleVisibility);
    return () => {
      active = false;
      clearInterval(interval);
      document.removeEventListener('visibilitychange', handleVisibility);
    };
  }, [intervalMs]);
  return { isRefreshing };
}
