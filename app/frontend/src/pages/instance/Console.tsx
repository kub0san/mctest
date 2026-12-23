// Console: a ticket-authenticated xterm over WS /instances/{id}/console/stream.
// The daemon's cursor is a byte offset into latest.log, shared by the stream and
// the logs API. On a drop we backfill from the last synced cursor over HTTP,
// skipping the lines the socket already rendered (same file, same reader), then
// reopen the socket at the new cursor: no gap and no duplicate line.

import { useCallback, useEffect, useRef, useState } from "react";
import type { Client } from "../../api/client";
import { openWS } from "../../api/ws";
import {
  CONSOLE_HISTORY_LIMIT,
  ConsoleXterm,
  type TerminalFactory,
  type TerminalHandle,
  type TerminalSize,
} from "../../components/ConsoleXterm";
import { Button } from "../../components/ui/Button";
import { Field } from "../../components/ui/Field";
import { Panel } from "../../components/ui/Panel";

/** LOG_PAGE_LIMIT is the logs API's max page (api/logs.go). */
const LOG_PAGE_LIMIT = 2000;
/** COMMAND_HISTORY_LIMIT bounds the arrow-up/down command ring. */
const COMMAND_HISTORY_LIMIT = 100;
/** RECONNECT_MS spaces reconnect attempts so a dead daemon is not hammered. */
const RECONNECT_MS = 300;

export interface ConsoleProps {
  client: Client;
  instanceId: string;
  /** createTerminal defaults to xterm; tests inject a fake. */
  createTerminal?: TerminalFactory;
}

/** pushBounded appends and keeps only the last limit entries. */
export function pushBounded<T>(ring: T[], entry: T, limit: number): T[] {
  const next = [...ring, entry];
  return next.length > limit ? next.slice(next.length - limit) : next;
}

type Status = "connecting" | "connected" | "reconnecting";

export function Console({ client, instanceId, createTerminal }: ConsoleProps) {
  const [status, setStatus] = useState<Status>("connecting");
  const [buffered, setBuffered] = useState(0);
  const [input, setInput] = useState("");
  const [search, setSearch] = useState("");

  const terminalRef = useRef<TerminalHandle | null>(null);
  const socketRef = useRef<WebSocket | null>(null);
  const linesRef = useRef<string[]>([]);
  const commandsRef = useRef<string[]>([]);
  const commandIndexRef = useRef(-1);
  const inputRef = useRef("");
  const sizeRef = useRef<TerminalSize | null>(null);
  const cursorRef = useRef(0);
  // Lines the socket rendered since the last cursor sync: the backfill has to
  // skip exactly these to stay duplicate-free.
  const pendingRef = useRef(0);

  const appendLine = useCallback((line: string) => {
    terminalRef.current?.write(line);
    linesRef.current = pushBounded(linesRef.current, line, CONSOLE_HISTORY_LIMIT);
    setBuffered(linesRef.current.length);
  }, []);

  const send = (frame: unknown) => {
    const socket = socketRef.current;
    // 1 is WebSocket.OPEN; the fake socket in tests has no static OPEN.
    if (socket && socket.readyState === 1) socket.send(JSON.stringify(frame));
  };

  const submit = async () => {
    const command = inputRef.current.trim();
    inputRef.current = "";
    commandIndexRef.current = -1;
    setInput("");
    if (!command) return;
    appendLine(`> ${command}`);
    commandsRef.current = pushBounded(commandsRef.current, command, COMMAND_HISTORY_LIMIT);
    try {
      const reply = await client.console.exec(instanceId, command);
      if (reply.output) appendLine(reply.output);
    } catch (err) {
      appendLine(`error: ${err instanceof Error ? err.message : String(err)}`);
    }
  };

  const historyPrev = () => {
    const commands = commandsRef.current;
    if (commands.length === 0) return;
    const index =
      commandIndexRef.current < 0
        ? commands.length - 1
        : Math.max(0, commandIndexRef.current - 1);
    commandIndexRef.current = index;
    inputRef.current = commands[index];
    setInput(inputRef.current);
  };

  const historyNext = () => {
    const commands = commandsRef.current;
    if (commandIndexRef.current < 0) return;
    const index = commandIndexRef.current + 1;
    if (index >= commands.length) {
      commandIndexRef.current = -1;
      inputRef.current = "";
    } else {
      commandIndexRef.current = index;
      inputRef.current = commands[index];
    }
    setInput(inputRef.current);
  };

  const handleTerminalData = (data: string) => {
    if (data === "\u001b[A") return historyPrev();
    if (data === "\u001b[B") return historyNext();
    for (const ch of data) {
      if (ch === "\r" || ch === "\n") {
        void submit();
        continue;
      }
      if (ch === "\u007f") {
        inputRef.current = inputRef.current.slice(0, -1);
      } else {
        inputRef.current += ch;
      }
    }
    setInput(inputRef.current);
  };

  const handleResize = (size: TerminalSize) => {
    sizeRef.current = size;
    send({ type: "resize", cols: size.cols, rows: size.rows });
  };

  useEffect(() => {
    let closed = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let generation = 0;

    // syncLogs pages the logs API from the last committed cursor to the tail.
    // Lines the socket already rendered are skipped on the first page after a
    // drop. Cursor and skip stay local: nothing is rendered or committed until
    // every page arrived, so a failed sync retries from the same point without
    // a gap or a duplicate.
    const syncLogs = async () => {
      let cursor = cursorRef.current;
      let skip = pendingRef.current;
      const lines: string[] = [];
      for (;;) {
        const chunk = await client.logs(instanceId, { cursor, limit: LOG_PAGE_LIMIT });
        let page = chunk.lines;
        if (skip > 0) {
          const drop = Math.min(skip, page.length);
          page = page.slice(drop);
          skip -= drop;
        }
        lines.push(...page);
        const advanced = chunk.cursor > cursor || chunk.lines.length > 0;
        cursor = Math.max(cursor, chunk.cursor);
        if (!advanced || chunk.lines.length < LOG_PAGE_LIMIT) break;
        if (closed) return;
      }
      lines.forEach(appendLine);
      cursorRef.current = cursor;
      pendingRef.current = 0;
    };

    const connect = async () => {
      if (closed) return;
      const gen = ++generation;
      try {
        const { ticket } = await client.wsTicket(`console:${instanceId}`);
        if (closed || gen !== generation) return;
        const socket = openWS(client.console.stream(instanceId, cursorRef.current), ticket, {
          onOpen: () => {
            setStatus("connected");
            // Re-assert the terminal size after every (re)connect: the daemon
            // does not persist it across sockets.
            const size = sizeRef.current;
            if (size) socket.send(JSON.stringify({ type: "resize", cols: size.cols, rows: size.rows }));
          },
          onFrame: (frame) => {
            const typed = frame as { type?: string; line?: string };
            if (typed.type === "line" && typeof typed.line === "string") {
              appendLine(typed.line);
              pendingRef.current++;
            }
          },
          onClose: () => {
            if (closed || gen !== generation) return;
            socketRef.current = null;
            void reconnect();
          },
        });
        socketRef.current = socket;
      } catch {
        void reconnect();
      }
    };

    const reconnect = async () => {
      if (closed) return;
      setStatus("reconnecting");
      timer = setTimeout(() => {
        void (async () => {
          try {
            await syncLogs();
          } catch {
            // Never connect at a partly-synced cursor: retry the backfill.
            void reconnect();
            return;
          }
          await connect();
        })();
      }, RECONNECT_MS);
    };

    void (async () => {
      try {
        await syncLogs();
      } catch {
        // Nothing was rendered or committed: the stream starts at cursor 0
        // and replays the log, so connecting is still gap- and duplicate-free.
      }
      await connect();
    })();

    return () => {
      closed = true;
      generation++;
      if (timer) clearTimeout(timer);
      socketRef.current?.close();
      socketRef.current = null;
    };
  }, [client, instanceId, appendLine]);

  const matches = search.trim()
    ? linesRef.current
        .filter((line) => line.toLowerCase().includes(search.trim().toLowerCase()))
        .slice(-50)
    : [];

  return (
    <Panel title="Console">
      <p data-testid="console-status">
        [{status}] buffered: <span data-testid="console-buffered">{buffered}</span> lines
      </p>
      <Field label="Search" htmlFor="console-search">
        <input
          id="console-search"
          type="search"
          value={search}
          onChange={(event) => setSearch(event.target.value)}
        />
      </Field>
      {matches.length > 0 && (
        <ul data-testid="console-matches">
          {matches.map((line, index) => (
            <li key={index}>{line}</li>
          ))}
        </ul>
      )}
      <ConsoleXterm
        createTerminal={createTerminal}
        onReady={(terminal) => {
          terminalRef.current = terminal;
        }}
        onData={handleTerminalData}
        onResize={handleResize}
      />
      <div className="toolbar">
        <Field label="Command" htmlFor="console-input">
          <input
            id="console-input"
            data-testid="console-input"
            value={input}
            onChange={(event) => {
              inputRef.current = event.target.value;
              setInput(event.target.value);
            }}
            onKeyDown={(event) => {
              if (event.key === "Enter") {
                event.preventDefault();
                void submit();
              } else if (event.key === "ArrowUp") {
                event.preventDefault();
                historyPrev();
              } else if (event.key === "ArrowDown") {
                event.preventDefault();
                historyNext();
              }
            }}
          />
        </Field>
        <Button onClick={() => void submit()}>Send</Button>
      </div>
    </Panel>
  );
}
