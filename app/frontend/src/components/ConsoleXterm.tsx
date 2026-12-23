// ConsoleXterm mounts the xterm terminal for the Console tab. The terminal is
// behind TerminalHandle so tests (jsdom has no canvas) inject a fake, while the
// real factory wires xterm plus the fit addon.

import { useEffect, useRef } from "react";
import { FitAddon } from "@xterm/addon-fit";
import { Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";

/** CONSOLE_HISTORY_LIMIT caps both xterm's scrollback and the local line ring. */
export const CONSOLE_HISTORY_LIMIT = 5000;

export interface TerminalSize {
  cols: number;
  rows: number;
}

export interface Disposable {
  dispose(): void;
}

/** TerminalHandle is the slice of xterm the console logic uses. */
export interface TerminalHandle {
  write(line: string): void;
  clear(): void;
  onData(handler: (input: string) => void): Disposable;
  onResize(handler: (size: TerminalSize) => void): Disposable;
  size(): TerminalSize;
  dispose(): void;
}

export type TerminalFactory = (host: HTMLElement) => TerminalHandle;

/** createXterm is the real terminal: xterm with the fit addon. */
export function createXterm(host: HTMLElement): TerminalHandle {
  const term = new Terminal({
    convertEol: true,
    scrollback: CONSOLE_HISTORY_LIMIT,
    fontFamily: "Consolas, monospace",
    fontSize: 12,
  });
  const fit = new FitAddon();
  term.loadAddon(fit);
  term.open(host);
  fit.fit();
  // FitAddon only measures at mount; refit when the host changes size
  // (window resize, tray restore, sidebar toggle). fit() itself no-ops when
  // the host is hidden or has no measurable size.
  const observer = new ResizeObserver(() => fit.fit());
  observer.observe(host);
  return {
    write: (line) => term.writeln(line),
    clear: () => term.clear(),
    onData: (handler) => term.onData(handler),
    onResize: (handler) => term.onResize(({ cols, rows }) => handler({ cols, rows })),
    size: () => ({ cols: term.cols, rows: term.rows }),
    dispose: () => {
      observer.disconnect();
      term.dispose();
    },
  };
}

export interface ConsoleXtermProps {
  /** createTerminal defaults to xterm; tests inject a fake. */
  createTerminal?: TerminalFactory;
  onReady?: (terminal: TerminalHandle) => void;
  onData?: (input: string) => void;
  onResize?: (size: TerminalSize) => void;
}

export function ConsoleXterm({
  createTerminal = createXterm,
  onReady,
  onData,
  onResize,
}: ConsoleXtermProps) {
  const hostRef = useRef<HTMLDivElement>(null);
  // Latest callbacks in refs: the terminal is created once, its handlers must
  // never hold a stale render's closures.
  const callbacks = useRef({ onReady, onData, onResize });
  callbacks.current = { onReady, onData, onResize };

  useEffect(() => {
    const host = hostRef.current;
    if (!host) return;
    const terminal = createTerminal(host);
    callbacks.current.onReady?.(terminal);
    const data = terminal.onData((input) => callbacks.current.onData?.(input));
    const resize = terminal.onResize((size) => callbacks.current.onResize?.(size));
    return () => {
      data.dispose();
      resize.dispose();
      terminal.dispose();
    };
  }, [createTerminal]);

  return (
    <div
      ref={hostRef}
      data-testid="console-terminal"
      style={{ height: 360, border: "1px solid #253052", borderRadius: 4, padding: 4 }}
    />
  );
}
