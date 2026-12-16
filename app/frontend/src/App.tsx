import { useEffect, useState } from "react";
import { DaemonService } from "../bindings/mctest/app";

// wsEventsURL turns the daemon base URL into the events socket URL. Credentials
// never go in a URL: the socket authenticates with a one-time ticket sent as
// its first frame (the daemon's ticket flow).
export function wsEventsURL(baseURL: string): string {
  return baseURL.replace(/^http/, "ws") + "/api/v1/events";
}

// assertNoSecretInURL is the client-side guard for the ticket flow: the URL
// must never carry a token or a ticket.
export function assertNoSecretInURL(url: string, ...secrets: string[]): void {
  for (const secret of secrets) {
    if (secret && url.includes(secret)) {
      throw new Error("credential leaked into the WebSocket URL");
    }
  }
}

type Status = "starting" | "ready" | "stale" | "error";

function App() {
  const [status, setStatus] = useState<Status>("starting");
  const [message, setMessage] = useState("Locating the daemon...");
  const [socketURL, setSocketURL] = useState("");
  const [events, setEvents] = useState<string[]>([]);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let socket: WebSocket | undefined;
    let cancelled = false;

    const connect = async () => {
      try {
        const baseURL = await DaemonService.EnsureDaemon();
        const ticket = await DaemonService.Ticket("events");
        const url = wsEventsURL(baseURL);
        assertNoSecretInURL(url, ticket);
        setSocketURL(url);
        setStatus("ready");
        setMessage("Connected to the events stream");

        socket = new WebSocket(url);
        socket.onopen = () => socket?.send(JSON.stringify({ type: "auth", ticket }));
        socket.onmessage = (event) =>
          setEvents((prev) => [String(event.data), ...prev].slice(0, 20));
        socket.onerror = () => setMessage("Events socket error");
      } catch (err) {
        if (cancelled) return;
        const text = err instanceof Error ? err.message : String(err);
        if (text.includes("STALE_DAEMON")) {
          setStatus("stale");
          // Blocking prompt: never talk to a stale daemon silently.
          if (window.confirm(`${text}\n\nRestart the daemon now?`)) {
            try {
              await DaemonService.RestartDaemon();
              setAttempt((n) => n + 1);
              return;
            } catch (restartErr) {
              setStatus("error");
              setMessage(restartErr instanceof Error ? restartErr.message : String(restartErr));
              return;
            }
          }
          setMessage("Blocked: the running daemon is stale. Restart it to continue.");
          return;
        }
        setStatus("error");
        setMessage(text);
      }
    };

    void connect();
    return () => {
      cancelled = true;
      socket?.close();
    };
  }, [attempt]);

  return (
    <main
      style={{
        fontFamily: "Consolas, monospace",
        background: "#06070f",
        color: "#d7e0ff",
        minHeight: "100vh",
        padding: "2rem",
      }}
    >
      <h1 style={{ fontSize: "1.1rem", margin: 0 }}>mctest desktop</h1>
      <p data-testid="status">
        [{status}] {message}
      </p>
      {socketURL && (
        <p style={{ color: "#7f8bb5" }}>
          events socket: <code>{socketURL}</code> (no token, no ticket)
        </p>
      )}
      <h2 style={{ fontSize: "0.9rem" }}>Recent events</h2>
      <ul>
        {events.length === 0 && <li style={{ color: "#7f8bb5" }}>none yet</li>}
        {events.map((event, i) => (
          <li key={i}>
            <code>{event}</code>
          </li>
        ))}
      </ul>
    </main>
  );
}

export default App;
