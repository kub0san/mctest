// WebSocket layer for the daemon streams. Credentials never go in a URL: a
// short-lived ticket is fetched over authenticated HTTP and sent as the first
// frame ("auth"), exactly as the daemon's ticket flow expects.

import { createClient } from "./client";
import type { Event } from "./types";
import { assertNoSecretInURL, wsURL } from "./url";

export { assertNoSecretInURL, wsURL };

/** EVENTS_PATH is the activity/event stream (ws/events.go). */
export const EVENTS_PATH = "/events";

/** EventHandlers receives stream callbacks; all are optional. */
export interface EventHandlers {
  onEvent?: (event: Event) => void;
  /** onFrame receives every parsed frame, including typed console frames. */
  onFrame?: (frame: unknown) => void;
  onOpen?: () => void;
  onError?: (event: unknown) => void;
  onClose?: () => void;
  /** onResync fires when the daemon's replay cursor is stale: drop it and
   * refetch full state. The socket itself stays open. */
  onResync?: () => void;
}

/** openWS opens a socket and authenticates it with ticket in the first frame. */
export function openWS(url: string, ticket: string, handlers: EventHandlers = {}): WebSocket {
  assertNoSecretInURL(url, ticket);
  const socket = new WebSocket(url);
  socket.onopen = () => {
    socket.send(JSON.stringify({ type: "auth", ticket }));
    handlers.onOpen?.();
  };
  socket.onmessage = (msg: MessageEvent) => {
    // Binary frames are not part of the JSON protocol: ignore them.
    if (typeof msg.data !== "string") return;
    let frame: Event | { type?: string } | null;
    try {
      frame = JSON.parse(msg.data) as Event | { type?: string } | null;
    } catch (err) {
      handlers.onError?.(err);
      return;
    }
    if (!frame || typeof frame !== "object") {
      handlers.onError?.(new Error("ignored non-object WebSocket frame"));
      return;
    }
    handlers.onFrame?.(frame);
    if (typeof (frame as Event).seq !== "number") {
      // Control frames carry no seq: "ready" after auth, "resync" when the
      // replay cursor fell out of the retention window.
      if (frame.type === "resync") handlers.onResync?.();
      return;
    }
    handlers.onEvent?.(frame as Event);
  };
  socket.onerror = (event) => handlers.onError?.(event);
  socket.onclose = () => handlers.onClose?.();
  return socket;
}

/** TicketSocket is a live event stream with cursor-aware reconnection. */
export interface TicketSocket {
  /** reconnect reopens the stream; useLastCursor resumes after the last seq. */
  reconnect(useLastCursor: boolean): Promise<void>;
  close(): void;
}

/**
 * openTicketWS mints a ticket for scope over authenticated HTTP, opens the
 * stream and keeps the newest event sequence for reconnects.
 */
export async function openTicketWS(
  baseURL: string,
  token: string,
  scope: string,
  handlers: EventHandlers = {},
): Promise<TicketSocket> {
  const client = createClient(baseURL, token);
  let lastEventSeq = 0;
  let socket: WebSocket | undefined;
  // generation silences the close of a socket we replaced on purpose; closed
  // silences every close after close().
  let generation = 0;
  let closed = false;

  const connect = async (cursor?: number): Promise<void> => {
    const { ticket } = await client.wsTicket(scope);
    const gen = ++generation;
    socket = openWS(wsURL(baseURL, EVENTS_PATH, cursor), ticket, {
      ...handlers,
      onEvent: (event) => {
        if (typeof event.seq === "number" && event.seq > lastEventSeq) lastEventSeq = event.seq;
        handlers.onEvent?.(event);
      },
      onResync: () => {
        lastEventSeq = 0;
        handlers.onResync?.();
      },
      onClose: () => {
        if (gen === generation && !closed) handlers.onClose?.();
      },
    });
  };

  await connect();

  return {
    async reconnect(useLastCursor: boolean): Promise<void> {
      generation++;
      socket?.close();
      // A cleared cursor (0 after a resync) reconnects without a cursor.
      await connect(useLastCursor && lastEventSeq > 0 ? lastEventSeq : undefined);
    },
    close(): void {
      closed = true;
      socket?.close();
    },
  };
}
