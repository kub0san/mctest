import { Fragment, useEffect, useMemo, useState } from "react";
import { DaemonService } from "../bindings/mctest/app";
import { createClient, type Client } from "./api/client";
import { OverviewPage } from "./pages/Overview";
import { Instances } from "./pages/Instances";
import { AgentActivity } from "./pages/AgentActivity";
import { Baselines } from "./pages/Baselines";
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
import { NAV_ITEMS, type NavId } from "./app/navigation";
import { AppShell } from "./components/layout/AppShell";
import { Sidebar } from "./components/layout/Sidebar";
import { Topbar } from "./components/layout/Topbar";
import { ShellGates } from "./components/ShellGates";
import { InstanceDetailHeader } from "./components/InstanceDetailHeader";
import { ConfirmDialog } from "./components/ui/ConfirmDialog";
import { StatusBadge, type BadgeTone } from "./components/ui/StatusBadge";

type Status = "starting" | "ready" | "stale" | "error";
// "create" is an action view, not a nav destination.
type View = NavId | "create";
type DetailTab = "overview" | "console" | "files" | "logs" | "players" | "plugins";

interface APIConfig {
  baseURL: string;
  token: string;
  class: string;
}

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
  const [view, setView] = useState<View>("overview");
  const [detailTab, setDetailTab] = useState<DetailTab>("overview");
  const [selectedInstanceId, setSelectedInstanceId] = useState<string | null>(null);
  // Bumped when the detail header finishes an operation so the open tab refetches.
  const [detailVersion, setDetailVersion] = useState(0);
  const [attempt, setAttempt] = useState(0);
  // Non-null while the stale-daemon prompt is open; holds the daemon's message.
  const [stalePrompt, setStalePrompt] = useState<string | null>(null);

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
          setStalePrompt(text);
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

  const navigate = (id: NavId) => {
    setView(id);
    setSelectedInstanceId(null);
    setDetailTab("overview");
  };

  const startCreate = () => {
    setView("create");
    setSelectedInstanceId(null);
    setDetailTab("overview");
  };

  const back = () => {
    setSelectedInstanceId(null);
    setDetailTab("overview");
    setView("instances");
  };

  const restartDaemon = async () => {
    setStalePrompt(null);
    try {
      await DaemonService.RestartDaemon();
      setAttempt((n) => n + 1);
    } catch (err) {
      setStatus("error");
      setMessage(err instanceof Error ? err.message : String(err));
    }
  };

  const connection: { label: string; tone: BadgeTone } =
    status === "ready"
      ? { label: "Daemon connected", tone: "success" }
      : status === "stale"
        ? { label: "Daemon stale", tone: "warning" }
        : status === "error"
          ? { label: "Daemon unreachable", tone: "danger" }
          : { label: "Connecting…", tone: "neutral" };

  const activeNav: NavId = selectedInstanceId
    ? "instances"
    : view === "create"
      ? "instances"
      : view;
  const navItem = NAV_ITEMS.find((item) => item.id === view);
  const title =
    selectedInstanceId ?? (view === "create" ? "Create instance" : (navItem?.label ?? "mctest"));

  function renderPage(readyClient: Client) {
    switch (view) {
      case "overview":
        return (
          <OverviewPage
            client={readyClient}
            stale={stale}
            refreshKey={resyncCount}
            onSelect={setSelectedInstanceId}
          />
        );
      case "instances":
        return (
          <Instances
            client={readyClient}
            stale={stale}
            refreshKey={resyncCount}
            onSelect={setSelectedInstanceId}
            onCreate={startCreate}
          />
        );
      case "projects":
        return (
          <Projects
            client={readyClient}
            credentialClass={credentialClass}
            stale={stale}
            refreshKey={resyncCount}
          />
        );
      case "baselines":
        return <Baselines client={readyClient} stale={stale} refreshKey={resyncCount} />;
      case "activity":
        return <AgentActivity client={readyClient} stale={stale} refreshKey={resyncCount} />;
      case "system":
        return (
          <System
            client={readyClient}
            credentialClass={credentialClass}
            stale={stale}
            refreshKey={resyncCount}
          />
        );
      case "create":
        return <CreateWizard client={readyClient} isAdmin={isAdmin} />;
    }
  }

  return (
    <AppShell
      sidebar={
        <Sidebar
          items={NAV_ITEMS}
          activeId={activeNav}
          onNavigate={navigate}
          onCreateInstance={startCreate}
          connection={connection}
        />
      }
      topbar={
        <Topbar
          title={title}
          back={selectedInstanceId ? { label: "Instances", onClick: back } : undefined}
          actions={stale ? <StatusBadge state="stale" label="Stale daemon" /> : undefined}
        />
      }
    >
      {client && <ShellGates client={client} isAdmin={isAdmin} />}
      <ConfirmDialog
        open={stalePrompt !== null}
        title="Restart the stale daemon?"
        description={stalePrompt ?? ""}
        confirmLabel="Restart daemon"
        onConfirm={() => void restartDaemon()}
        onCancel={() => setStalePrompt(null)}
      />
      {selectedInstanceId ? (
        <section>
          <InstanceDetailHeader
            client={client!}
            instanceId={selectedInstanceId}
            onBack={back}
            onChanged={() => setDetailVersion((n) => n + 1)}
          />
          <nav className="tab-bar" aria-label="Instance sections">
            {DETAIL_TABS.map((t) => (
              <button
                key={t.id}
                type="button"
                onClick={() => setDetailTab(t.id)}
                aria-pressed={detailTab === t.id}
                className={`tab${detailTab === t.id ? " is-active" : ""}`}
              >
                {t.label}
              </button>
            ))}
          </nav>
          <Fragment key={detailVersion}>
            {detailPage(detailTab, client!, selectedInstanceId)}
          </Fragment>
        </section>
      ) : status !== "ready" || !client ? (
        <div data-testid="status" className="status-block">
          <p>
            [{status}] {message}
          </p>
          {detail && <p className="status-detail">{detail}</p>}
        </div>
      ) : (
        renderPage(client)
      )}
    </AppShell>
  );
}

export default App;
