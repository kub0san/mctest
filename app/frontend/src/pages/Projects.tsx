// Projects: the registered project builds and their artifacts, plus the
// deploy control. GET /projects answers {projects:[{dir,task,jar_glob,
// timeout_ns}]} - rows carry no id, so it is derived from the directory's base
// name exactly like project.Entry.ID. Builds return a BuildArtifact (not an
// operation) and deploy answers 204: neither is polled.

import { useCallback, useEffect, useState } from "react";
import { FolderKanban } from "lucide-react";
import { ApiError, type Client } from "../api/client";
import type { BuildArtifact, Instance, Project } from "../api/types";
import { DeployControl, type BuildOutput } from "../components/DeployControl";
import { Button } from "../components/ui/Button";
import { EmptyState } from "../components/ui/EmptyState";
import { Panel } from "../components/ui/Panel";
import { Table, TBody, TD, TH, THead, TR } from "../components/ui/Table";
import { StateView } from "../ui/StateView";
import { classifyError, loading, type ViewState } from "../ui/state";

/** ProjectRow is the slice of GET /projects this page renders. */
interface ProjectRow {
  id: string;
  dir: string;
  task: string;
  jarGlob: string;
}

/** projectID mirrors project.Entry.ID: the base name of the directory. */
export function projectID(dir: string): string {
  const parts = dir.split(/[\\/]+/).filter(Boolean);
  return parts[parts.length - 1] ?? dir;
}

/** projectRow narrows one wire row; unknown fields are ignored. */
function projectRow(raw: Project): ProjectRow {
  const text = (v: unknown) => (typeof v === "string" ? v : "");
  const dir = text(raw.dir);
  return {
    id: projectID(dir),
    dir,
    task: text(raw.task),
    jarGlob: text(raw.jar_glob),
  };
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
  // Built artifacts are the only artifact source the wire offers: GET
  // /projects carries no builds, so they accumulate from build replies.
  const [artifacts, setArtifacts] = useState<BuildOutput[]>([]);

  useEffect(() => {
    let cancelled = false;
    // A refetch keeps the current rows on screen; only the first load is loading.
    setState((prev) => (prev.kind === "ready" ? prev : loading()));
    Promise.all([client.projects.list(), client.instances.list()])
      .then(([page, instances]) => {
        if (cancelled) return;
        const rows = (page.projects ?? []).map(projectRow);
        setState({ kind: "ready", data: { rows, instances } });
      })
      .catch((err: unknown) => {
        if (!cancelled) setState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, refreshKey, attempt]);

  const reload = useCallback(() => setAttempt((n) => n + 1), []);
  const addArtifact = useCallback((artifact: BuildArtifact) => {
    if (!artifact.path) return;
    setArtifacts((prev) =>
      prev.some((a) => a.path === artifact.path)
        ? prev
        : [...prev, { path: artifact.path, label: artifact.path }],
    );
  }, []);

  return (
    <section className="page-stack">
      {stale && <p role="alert">{stale}</p>}
      <StateView state={state} label="projects">
        {(data) =>
          data.rows.length === 0 ? (
            <Panel title="Projects">
              <EmptyState
                icon={FolderKanban}
                title="No projects registered"
                description="Add project directories to the daemon's config to build and deploy them."
              />
            </Panel>
          ) : (
            <>
              <Panel title="Projects">
                <Table>
                  <THead>
                    <TR>
                      <TH>Project</TH>
                      <TH>Directory</TH>
                      <TH>Task</TH>
                      <TH>Build</TH>
                    </TR>
                  </THead>
                  <TBody>
                    {data.rows.map((row) => (
                      <ProjectRows
                        key={row.id}
                        client={client}
                        row={row}
                        credentialClass={credentialClass}
                        onBuilt={addArtifact}
                        onReload={reload}
                      />
                    ))}
                  </TBody>
                </Table>
              </Panel>
              <DeployControl
                client={client}
                artifacts={artifacts}
                instances={data.instances}
                credentialClass={credentialClass}
              />
            </>
          )
        }
      </StateView>
    </section>
  );
}

/** errorText keeps the daemon's code visible next to its message. */
function errorText(err: Error): string {
  return err instanceof ApiError ? `${err.code}: ${err.message}` : err.message;
}

function ProjectRows({
  client,
  row,
  credentialClass,
  onBuilt,
  onReload,
}: {
  client: Client;
  row: ProjectRow;
  credentialClass: string;
  onBuilt: (artifact: BuildArtifact) => void;
  onReload: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<Error | null>(null);
  const [artifact, setArtifact] = useState<BuildArtifact | null>(null);

  // Only a scope denial on an agent credential means "needs allow_build";
  // other 4xx (404, 409, ...) are real errors and keep their own message.
  const buildDenied =
    error instanceof ApiError &&
    error.code === "FORBIDDEN_SCOPE" &&
    error.status === 403 &&
    credentialClass === "agent";

  const build = async () => {
    setBusy(true);
    setError(null);
    setArtifact(null);
    try {
      const built = await client.projects.build(row.id);
      setArtifact(built);
      onBuilt(built);
      onReload();
    } catch (err: unknown) {
      setError(err instanceof Error ? err : new Error(String(err)));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <TR data-testid="project-card">
        <TD>
          <strong data-testid="project-id">{row.id}</strong>
        </TD>
        <TD>{row.dir}</TD>
        <TD data-testid="project-task">
          {row.task} · {row.jarGlob}
        </TD>
        <TD>
          <Button
            size="sm"
            onClick={() => void build()}
            disabled={busy}
            loading={busy}
            aria-label={`Build ${row.id}`}
          >
            Build
          </Button>
        </TD>
      </TR>
      {(busy || error || artifact) && (
        <TR>
          <TD colSpan={4}>
            {busy && <p role="status">Building {row.id}…</p>}
            {artifact && <p role="status">Built {artifact.path}</p>}
            {error &&
              (buildDenied ? (
                <>
                  <p role="alert">Access denied: {error.message}</p>
                  <p role="status">
                    Builds need allow_build for agent credentials; ask an admin to mint one.
                  </p>
                </>
              ) : (
                <p role="alert">{errorText(error)}</p>
              ))}
          </TD>
        </TR>
      )}
    </>
  );
}
