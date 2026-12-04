export function RefreshStatus({
  at,
  loading,
}: {
  at: Date | null;
  loading: boolean;
}) {
  return (
    <p className="mb-4 text-xs text-gray-500 dark:text-gray-400" role="status">
      {loading
        ? 'Updating…'
        : at
          ? `Updated ${at.toLocaleTimeString()}`
          : 'Waiting for data'}
    </p>
  );
}
