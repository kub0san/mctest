// One events stream for the whole app. A disconnect raises the stale banner
// and reconnects from the last event seq; a resync frame drops the cursor and
// bumps resyncCount so screens refetch full state.

import { useEffect, useState } from "react";
import { openTicketWS, type TicketSocket } from "../api/ws";

export interface EventStreamState {
  /** Non-null while the stream is down or reconnecting. */
  stale: string | null;
  /** Bumped on a resync frame: screens drop caches and refetch. */
  resyncCount: number;
}

export function useEventStream(baseURL: string | null, token: string | null): EventStreamState {
  const [stale, setStale] = useState<string | null>(null);
  const [resyncCount, setResyncCount] = useState(0);

  useEffect(() => {
    if (!baseURL || !token) return;
    let cancelled = false;
    let socket: TicketSocket | undefined;

    const connect = async (): Promise<void> => {
      try {
        const opened = await openTicketWS(baseURL, token, "events", {
          onOpen: () => {
            if (!cancelled) setStale(null);
          },
          onResync: () => {
            if (!cancelled) setResyncCount((n) => n + 1);
          },
          onClose: () => {
            if (cancelled) return;
            setStale("Events stream disconnected; reconnecting from the last event");
            void socket?.reconnect(true).catch(() => {
              if (!cancelled) setStale("Events stream disconnected; the daemon is unreachable");
            });
          },
        });
        if (cancelled) {
          opened.close();
          return;
        }
        socket = opened;
      } catch (err) {
        if (!cancelled) setStale(err instanceof Error ? err.message : String(err));
      }
    };

    void connect();
    return () => {
      cancelled = true;
      socket?.close();
    };
  }, [baseURL, token]);

  return { stale, resyncCount };
}
