import { useEffect, useMemo, useState } from "react";
import { DaemonService } from "../bindings/mctest/app";
import { createClient, type Client } from "./api/client";
import { Dashboard } from "./pages/Dashboard";
import { Instances } from "./pages/Instances";
import { AgentActivity } from "./pages/AgentActivity";
import { useEventStream } from "./ui/events";

type Status = "starting" | "ready" | "stale" | "error";
type Tab = "dashboard" | "instances" | "activity";

interface APIConfig {
  baseURL: string;
  token: string;
}

// Templates, Testing, Performance and Tests tabs are hidden until scheduled:
// they are simply not rendered.
const TABS: { id: Tab; label: string }[] = [
  { id: "dashboard", label: "Dashboard" },
  { id: "instances", label: "Instances" },
  { id: "activity", label: "Agent Activity" },
];

// The UI builds its typed client from the Go-owned APIConfig binding. The
// token stays in memory: never hardcoded, logged or put in a URL.
function App() {
  const [status, setStatus] = useState<Status>("starting");
  const [message, setMessage] = useState("Locating the daemon...");
  const [detail, setDetail] = useState("");
  const [config, setConfig] = useState<APIConfig | null>(null);
  const [tab, setTab] = useState<Tab>("dashboard");
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let cancelled = false;

    const connect = async () => {
      try {
        await DaemonService.EnsureDaemon();
        const cfg = await DaemonService.APIConfig();
        if (!cfg) throw new Error("the daemon returned no API configuration");
        if (cancelled) return;
        setConfig({ baseURL: cfg.BaseURL, token: cfg.Token });
        setStatus("ready");
        setMessage("Connected");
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
        if (/failed to fetch|fetch failed|networkerror/i.test(text)) {
          // The webview could not reach the daemon at all: lead with the likely
          // cause, keep the raw error as secondary detail.
          setMessage("Daemon unreachable - is mctest running?");
          setDetail(text);
        } else {
          setMessage(text);
          setDetail("");
        }
      }
    };

    void connect();
    return () => {
      cancelled = true;
    };
  }, [attempt]);

  const client: Client | null = useMemo(
    () => (config ? createClient(config.baseURL, config.token) : null),
    [config],
  );
  const { stale, resyncCount } = useEventStream(
    config?.baseURL ?? null,
    config?.token ?? null,
  );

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
      <nav style={{ display: "flex", gap: "0.5rem", margin: "1rem 0" }}>
        {TABS.map((t) => (
          <button
            key={t.id}
            onClick={() => setTab(t.id)}
            aria-pressed={tab === t.id}
            style={{
              background: tab === t.id ? "#253052" : "transparent",
              color: "inherit",
              border: "1px solid #253052",
              borderRadius: 4,
              padding: "0.3rem 0.7rem",
              cursor: "pointer",
            }}
          >
            {t.label}
          </button>
        ))}
      </nav>
      {status !== "ready" || !client ? (
        <div data-testid="status">
          <p>
            [{status}] {message}
          </p>
          {detail && <p style={{ fontSize: "0.75rem", opacity: 0.6 }}>{detail}</p>}
        </div>
      ) : (
        <>
          {tab === "dashboard" && (
            <Dashboard client={client} stale={stale} refreshKey={resyncCount} />
          )}
          {tab === "instances" && (
            <Instances client={client} stale={stale} refreshKey={resyncCount} />
          )}
          {tab === "activity" && (
            <AgentActivity client={client} stale={stale} refreshKey={resyncCount} />
          )}
        </>
      )}
    </main>
  );
}

export default App;
