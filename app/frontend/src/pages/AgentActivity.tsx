// Activity: the audited event feed. Each row names the owner, session, action,
// result and detail. GET /activity pages forward from `cursor` oldest-first
// and answers next_cursor, so "Load more" walks the whole history instead of
// stopping at the first page.

import { useEffect, useState } from "react";
import { Activity } from "lucide-react";
import type { Client } from "../api/client";
import type { Event } from "../api/types";
import { Button } from "../components/ui/Button";
import { EmptyState } from "../components/ui/EmptyState";
import { Panel } from "../components/ui/Panel";
import { Table, TBody, TD, TH, THead, TR } from "../components/ui/Table";
import { StateView } from "../ui/StateView";
import { classifyError, loading, type ViewState } from "../ui/state";

const PAGE_SIZE = 50;

export interface AgentActivityProps {
  client: Client;
  /** Events-stream problem shown above the feed. */
  stale?: string | null;
  /** Bumped on resync: refetch from the beginning. */
  refreshKey?: number;
}

/** merge appends a page, keeping one row per seq. */
function merge(prev: Event[], page: Event[]): Event[] {
  const bySeq = new Map(prev.map((event) => [event.seq, event]));
  for (const event of page) bySeq.set(event.seq, event);
  return [...bySeq.values()];
}

export function AgentActivity({ client, stale, refreshKey = 0 }: AgentActivityProps) {
  const [state, setState] = useState<ViewState<Event[]>>(loading());
  // cursor is the position of the last loaded page; nextCursor is where the
  // daemon says to continue. nextCursor > cursor means at least one more page.
  const [cursor, setCursor] = useState(0);
  const [nextCursor, setNextCursor] = useState(0);
  const [loadingMore, setLoadingMore] = useState(false);
  const [moreError, setMoreError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    setState(loading());
    setCursor(0);
    setNextCursor(0);
    setMoreError(null);
    client
      .activity({ cursor: 0, limit: PAGE_SIZE })
      .then((page) => {
        if (cancelled) return;
        setNextCursor(page.next_cursor);
        setState({ kind: "ready", data: page.items });
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey]);

  const loadMore = async () => {
    setLoadingMore(true);
    setMoreError(null);
    try {
      const page = await client.activity({ cursor: nextCursor, limit: PAGE_SIZE });
      setState((prev) =>
        prev.kind === "ready" ? { kind: "ready", data: merge(prev.data, page.items) } : prev,
      );
      setCursor(nextCursor);
      setNextCursor(page.next_cursor);
    } catch (err: unknown) {
      setMoreError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoadingMore(false);
    }
  };

  const hasMore = nextCursor > cursor;

  return (
    <section className="page-stack">
      {stale && <p role="alert">{stale}</p>}
      <Panel title="Activity">
        <StateView state={state} label="activity">
          {(events) =>
            events.length === 0 ? (
              <EmptyState
                icon={Activity}
                title="No activity yet"
                description="Agent actions appear here as they happen."
              />
            ) : (
              <>
                <Table>
                  <THead>
                    <TR>
                      <TH>Owner</TH>
                      <TH>Session</TH>
                      <TH>Action</TH>
                      <TH>Result</TH>
                      <TH>Detail</TH>
                    </TR>
                  </THead>
                  <TBody>
                    {events.map((event) => (
                      <TR key={event.seq} data-testid="activity-row">
                        <TD>{event.owner || "unknown owner"}</TD>
                        <TD>{event.session_id || "-"}</TD>
                        <TD>{event.action || event.type}</TD>
                        <TD>{event.result || "event"}</TD>
                        <TD>{event.detail || "-"}</TD>
                      </TR>
                    ))}
                  </TBody>
                </Table>
                {hasMore && (
                  <Button onClick={() => void loadMore()} loading={loadingMore} disabled={loadingMore}>
                    Load more
                  </Button>
                )}
                {moreError && <p role="alert">{moreError}</p>}
              </>
            )
          }
        </StateView>
      </Panel>
    </section>
  );
}
