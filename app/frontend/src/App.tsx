import { useEffect, useMemo, useState } from "react";
import { DaemonService } from "../bindings/mctest/app";
import { createClient, type Client } from "./api/client";
import { Dashboard } from "./pages/Dashboard";
import { Instances } from "./pages/Instances";
import { AgentActivity } from "./pages/AgentActivity";
import { Projects } from "./pages/Projects";
import { System } from "./pages/System";
import { CreateWizard } from "./pages/CreateWizard";
import { Overview } from "./pages/instance/Overview";
import { Console } from "./pages/instance/Console";
import { Files } from "./pages/instance/Files";
import { Logs } from "./pages/instance/Logs";
import { Players } from "./pages/instance/Players";
import { Plugins } from "./pages/instance/Plugins";
import { useEventStream } from "./ui/events";

type Status = "starting" | "ready" | "stale" | "error";
type Tab = "dashboard" | "instances" | "activity" | "projects" | "system" | "wizard";
type DetailTab = "overview" | "console" | "files" | "logs" | "players" | "plugins";

interface APIConfig {
  baseURL: string;
  token: string;
  class: string;
}

// Templates, Testing, Performance and Tests tabs are hidden until scheduled:
// they are simply not rendered.
const TABS: { id: Tab; label: string }[] = [
  { id: "dashboard", label: "Dashboard" },
  { id: "instances", label: "Instances" },
  { id: "activity", label: "Agent Activity" },
  { id: "projects", label: "Projects" },
  { id: "system", label: "System" },
  { id: "wizard", label: "Wizard" },
];

const DETAIL_TABS: { id: DetailTab; label: string }[] = [
  { id: "overview", label: "Overview" },
  { id: "console", label: "Console" },
  { id: "files", label: "Files" },
  { id: "logs", label: "Logs" },
  { id: "players", label: "Players" },
  { id: "plugins", label: "Plugins" },
];

function detailPage(id: DetailTab, client: Client, instanceId: string) {
  switch (id) {
    case "overview":
      return <Overview client={client} instanceId={instanceId} />;
    case "console":
      return <Console client={client} instanceId={instanceId} />;
    case "files":
      return <Files client={client} instanceId={instanceId} />;
    case "logs":
      return <Logs client={client} instanceId={instanceId} />;
    case "players":
      return <Players client={client} instanceId={instanceId} />;
    case "plugins":
      return <Plugins client={client} instanceId={instanceId} />;
  }
}

// The UI builds its typed client from the Go-owned APIConfig binding. The
// token stays in memory: never hardcoded, logged or put in a URL.
function App() {
  const [status, setStatus] = useState<Status>("starting");
  const [message, setMessage] = useState("Locating the daemon...");
  const [detail, setDetail] = useState("");
  const [config, setConfig] = useState<APIConfig | null>(null);
  const [tab, setTab] = useState<Tab>("dashboard");
  const [detailTab, setDetailTab] = useState<DetailTab>("overview");
  const [selectedInstanceId, setSelectedInstanceId] = useState<string | null>(null);
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let cancelled = false;

    const connect = async () => {
      try {
        await DaemonService.EnsureDaemon();
        const cfg = await DaemonService.APIConfig();
        if (!cfg) throw new Error("the daemon returned no API configuration");
        if (cancelled) return;
        setConfig({ baseURL: cfg.BaseURL, token: cfg.Token, class: cfg.Class });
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
  const credentialClass = config?.class ?? "";
  const isAdmin = credentialClass === "admin";
  const { stale, resyncCount } = useEventStream(
    config?.baseURL ?? null,
    config?.token ?? null,
  );

  const back = () => {
    setSelectedInstanceId(null);
    setDetailTab("overview");
    setTab("instances");
  };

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
      {selectedInstanceId ? (
        <section style={{ marginBottom: "1rem" }}>
          <button onClick={back} style={{ background: "transparent", border: "1px solid #253052", color: "inherit", padding: "0.3rem 0.7rem", cursor: "pointer" }}>
            ← Instances
          </button>
          <h2 style={{ margin: "1rem 0 0.5rem 0" }}>{selectedInstanceId}</h2>
          <nav style={{ display: "flex", gap: "0.5rem", margin: "0.5rem 0 1rem" }}>
            {DETAIL_TABS.map((t) => (
              <button
                key={t.id}
                onClick={() => setDetailTab(t.id)}
                aria-pressed={detailTab === t.id}
                style={{
                  background: detailTab === t.id ? "#253052" : "transparent",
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
          {detailPage(detailTab, client!, selectedInstanceId)}
        </section>
      ) : (
        <>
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
                <Instances
                  client={client}
                  stale={stale}
                  refreshKey={resyncCount}
                  onSelect={setSelectedInstanceId}
                />
              )}
              {tab === "activity" && (
                <AgentActivity client={client} stale={stale} refreshKey={resyncCount} />
              )}
              {tab === "projects" && (
                <Projects
                  client={client}
                  credentialClass={credentialClass}
                  stale={stale}
                  refreshKey={resyncCount}
                />
              )}
              {tab === "system" && (
                <System
                  client={client}
                  credentialClass={credentialClass}
                  stale={stale}
                  refreshKey={resyncCount}
                />
              )}
              {tab === "wizard" && (
                <CreateWizard client={client} isAdmin={isAdmin} />
              )}
            </>
          )}
        </>
      )}
    </main>
  );
}

export default App;
