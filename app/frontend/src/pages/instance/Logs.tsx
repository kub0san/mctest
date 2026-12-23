// Logs: bounded, cursor-based paging over GET /instances/{id}/logs. The v1 API
// is forward-only (cursor is a byte offset into latest.log), so this tab starts
// at the oldest available line and pages forward; there is no reverse page to
// load older history from.

import { useEffect, useRef, useState } from "react";
import type { Client } from "../../api/client";
import { Button } from "../../components/ui/Button";
import { Panel } from "../../components/ui/Panel";

/** LOGS_PAGE default page size; the daemon caps limit at 2000. */
const LOGS_PAGE = 200;

export interface LogsProps {
  client: Client;
  instanceId: string;
}

export function Logs({ client, instanceId }: LogsProps) {
  const [lines, setLines] = useState<string[]>([]);
  const [hasMore, setHasMore] = useState(true);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const cursorRef = useRef(0);

  const loadMore = async () => {
    if (loading) return;
    setLoading(true);
    try {
      const chunk = await client.logs(instanceId, { cursor: cursorRef.current, limit: LOGS_PAGE });
      cursorRef.current = chunk.cursor;
      setLines((previous) => [...previous, ...chunk.lines]);
      setHasMore(chunk.lines.length === LOGS_PAGE);
      setError(null);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void loadMore();
    // Initial page only; the button drives later pages.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [client, instanceId]);

  return (
    <Panel
      title="Logs"
      actions={
        <Button size="sm" onClick={() => void loadMore()} disabled={loading || !hasMore}>
          {loading ? "Loading…" : hasMore ? "Load more lines" : "End of log"}
        </Button>
      }
    >
      {error && <p role="alert">Logs unavailable: {error}</p>}
      <pre data-testid="logs-lines" style={{ maxHeight: 420, overflow: "auto" }}>
        {lines.join("\n")}
      </pre>
    </Panel>
  );
}
