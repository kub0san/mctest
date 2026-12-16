// Projects: the registered project builds and their artifacts, plus the
// deploy control. Rows come from GET /projects; the Go shape is not published
// yet, so projectRow reads only the fields this page needs and ignores the
// rest. Builds start an operation through the typed client and poll it.

import { useCallback, useEffect, useState } from "react";
import type { Client } from "../api/client";
import type { Instance, Project } from "../api/types";
import {
  DeployControl,
  OperationView,
  useOperationRun,
  type BuildOutput,
} from "../components/DeployControl";
import { StateView } from "../ui/StateView";
import { classifyError, empty, loading, type ViewState } from "../ui/state";

/** ProjectRow is the slice of GET /projects this page renders. */
interface ProjectRow {
  id: string;
  dir: string;
  task: string;
  jarGlob: string;
  outputs: BuildOutput[];
}

/** projectRow narrows one wire row; unknown fields are ignored. */
function projectRow(raw: Project): ProjectRow {
  const text = (v: unknown) => (typeof v === "string" ? v : "");
  const builds = Array.isArray(raw.builds) ? raw.builds : [];
  const outputs: BuildOutput[] = [];
  for (const entry of builds) {
    const row: Record<string, unknown> | null =
      typeof entry === "string"
        ? { path: entry }
        : entry && typeof entry === "object"
          ? (entry as Record<string, unknown>)
          : null;
    if (!row) continue;
    const path = text(row.path) || text(row.jar_path);
    // A failed build has no output to deploy.
    const state = text(row.state) || text(row.status);
    if (!path || (state && state !== "succeeded")) continue;
    outputs.push({ path, label: text(row.label) || path });
  }
  return {
    id: text(raw.id),
    dir: text(raw.dir),
    task: text(raw.task),
    jarGlob: text(raw.jar_glob),
    outputs,
  };
}

/** uniqueOutputs dedupes artifacts across projects by jar path. */
function uniqueOutputs(rows: ProjectRow[]): BuildOutput[] {
  const byPath = new Map<string, BuildOutput>();
  for (const row of rows) for (const output of row.outputs) byPath.set(output.path, output);
  return [...byPath.values()];
}

interface ProjectsData {
  rows: ProjectRow[];
  instances: Instance[];
}

export interface ProjectsProps {
  client: Client;
  /** APIConfig Class: "admin" or "agent"; gates deploy targets. */
  credentialClass: string;
  /** Events-stream problem shown above the list. */
  stale?: string | null;
  /** Bumped on resync: refetch full state. */
  refreshKey?: number;
}

export function Projects({ client, credentialClass, stale, refreshKey = 0 }: ProjectsProps) {
  const [state, setState] = useState<ViewState<ProjectsData>>(loading());
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let cancelled = false;
    // A refetch keeps the current rows on screen; only the first load is loading.
    setState((prev) => (prev.kind === "ready" ? prev : loading()));
    Promise.all([client.projects.list(), client.instances.list()])
      .then(([projects, instances]) => {
        if (cancelled) return;
        if (projects.length === 0) {
          setState(empty());
          return;
        }
        setState({ kind: "ready", data: { rows: projects.map(projectRow), instances } });
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey, attempt]);

  const reload = useCallback(() => setAttempt((n) => n + 1), []);
  const artifacts = state.kind === "ready" ? uniqueOutputs(state.data.rows) : [];

  return (
    <section>
      <h2>Projects</h2>
      {stale && <p role="alert">{stale}</p>}
      <StateView state={state} label="projects">
        {(data) => (
          <>
            {data.rows.map((row) => (
              <ProjectCard
                key={row.id}
                client={client}
                row={row}
                credentialClass={credentialClass}
                onBuilt={reload}
              />
            ))}
            <DeployControl
              client={client}
              artifacts={artifacts}
              instances={data.instances}
              credentialClass={credentialClass}
            />
          </>
        )}
      </StateView>
    </section>
  );
}

function ProjectCard({
  client,
  row,
  credentialClass,
  onBuilt,
}: {
  client: Client;
  row: ProjectRow;
  credentialClass: string;
  onBuilt: () => void;
}) {
  const { run, start } = useOperationRun(client);
  const busy = run.kind === "running";
  // Only a scope denial on an agent credential means "needs allow_build";
  // other 4xx (404, 409, ...) are real errors and keep their own message.
  const buildDenied =
    run.kind === "blocked" &&
    run.code === "FORBIDDEN_SCOPE" &&
    run.status === 403 &&
    credentialClass === "agent";

  const build = async () => {
    const done = await start(() => client.projects.build(row.id));
    if (done?.State === "succeeded") onBuilt();
  };

  return (
    <article
      data-testid="project-card"
      style={{ border: "1px solid #253052", borderRadius: 6, padding: "0.75rem 1rem", margin: "0.5rem 0" }}
    >
      <strong data-testid="project-id">{row.id}</strong>
      <div>{row.dir}</div>
      <div data-testid="project-task" style={{ color: "#7f8bb5" }}>
        task {row.task} · {row.jarGlob}
      </div>
      <button onClick={() => void build()} disabled={busy} aria-label={`Build ${row.id}`}>
        Build
      </button>
      <OperationView run={run} />
      {buildDenied && (
        <p role="status">Builds need allow_build for agent credentials; ask an admin to mint one.</p>
      )}
    </article>
  );
}
