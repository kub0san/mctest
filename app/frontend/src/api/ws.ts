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
  onOpen?: () => void;
  onError?: (event: unknown) => void;
  onClose?: () => void;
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
    handlers.onEvent?.(JSON.parse(String(msg.data)) as Event);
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

  const tracked: EventHandlers = {
    ...handlers,
    onEvent: (event) => {
      if (typeof event.seq === "number" && event.seq > lastEventSeq) lastEventSeq = event.seq;
      handlers.onEvent?.(event);
    },
  };

  const connect = async (cursor?: number): Promise<void> => {
    const { ticket } = await client.wsTicket(scope);
    socket = openWS(wsURL(baseURL, EVENTS_PATH, cursor), ticket, tracked);
  };

  await connect();

  return {
    async reconnect(useLastCursor: boolean): Promise<void> {
      socket?.close();
      await connect(useLastCursor ? lastEventSeq : undefined);
    },
    close(): void {
      socket?.close();
    },
  };
}
