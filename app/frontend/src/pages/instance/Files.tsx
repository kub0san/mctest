// Files: read-only browse and content viewer for an instance's server root.
// The daemon exposes only GET list/content, so this tab never offers a
// destructive control: navigation is the whole surface.

import { useEffect, useState } from "react";
import { FolderOpen } from "lucide-react";
import type { Client } from "../../api/client";
import type { FileContent, FileEntry, FileList } from "../../api/types";
import { Button } from "../../components/ui/Button";
import { EmptyState } from "../../components/ui/EmptyState";
import { Panel } from "../../components/ui/Panel";
import { Table, TBody, TD, TH, THead, TR } from "../../components/ui/Table";
import { StateView } from "../../ui/StateView";
import { classifyError, fromData, loading, type ViewState } from "../../ui/state";

export interface FilesProps {
  client: Client;
  instanceId: string;
}

/** joinPath keeps daemon-relative paths in forward-slash form (api/files.go). */
function joinPath(dir: string, name: string): string {
  return dir ? `${dir}/${name}` : name;
}

function parentPath(path: string): string {
  const cut = path.lastIndexOf("/");
  return cut < 0 ? "" : path.slice(0, cut);
}

export function Files({ client, instanceId }: FilesProps) {
  const [path, setPath] = useState("");
  const [listState, setListState] = useState<ViewState<FileList>>(loading());
  const [fileState, setFileState] = useState<ViewState<FileContent> | null>(null);

  useEffect(() => {
    let cancelled = false;
    setListState(loading());
    client.files
      .list(instanceId, path ? { path } : {})
      .then((data) => {
        if (!cancelled) setListState(fromData(data));
      })
      .catch((err: unknown) => {
        if (!cancelled) setListState(classifyError(err));
      });
    return () => {
      cancelled = true;
    };
  }, [client, instanceId, path]);

  const open = (entry: FileEntry) => {
    if (entry.dir) {
      setFileState(null);
      setPath(joinPath(path, entry.name));
      return;
    }
    setFileState(loading());
    client.files
      .content(instanceId, { path: joinPath(path, entry.name) })
      .then((data) => setFileState(fromData(data)))
      .catch((err: unknown) => setFileState(classifyError(err)));
  };

  return (
    <section className="page-stack">
      <Panel
        title="Files"
        actions={
          <div className="row-actions">
            <Button size="sm" onClick={() => setPath(parentPath(path))} disabled={!path}>
              Up
            </Button>
            <span data-testid="files-path">{path || "."}</span>
            <span role="note">read-only</span>
          </div>
        }
      >
        <StateView state={listState} label="files">
          {(list) =>
            list.entries.length === 0 ? (
              <EmptyState
                icon={FolderOpen}
                title="Empty directory"
                description="This folder has no entries."
              />
            ) : (
              <Table>
                <THead>
                  <TR>
                    <TH>Name</TH>
                    <TH>Type</TH>
                    <TH>Size</TH>
                    <TH>Modified</TH>
                  </TR>
                </THead>
                <TBody>
                  {list.entries.map((entry) => (
                    <TR key={entry.name}>
                      <TD>
                        <Button
                          variant="ghost"
                          size="sm"
                          data-testid={`file-entry-${entry.name}`}
                          onClick={() => open(entry)}
                        >
                          {entry.dir ? "📁" : "📄"} {entry.name}
                          {entry.dir ? "/" : ""}
                        </Button>
                      </TD>
                      <TD>{entry.dir ? "directory" : "file"}</TD>
                      <TD>{entry.dir ? "-" : `${entry.size} B`}</TD>
                      <TD>{entry.mod_time}</TD>
                    </TR>
                  ))}
                </TBody>
              </Table>
            )
          }
        </StateView>
      </Panel>

      <Panel title="Content">
        {fileState ? (
          <StateView state={fileState} label="file content">
            {(file) => <pre data-testid="file-content">{file.content}</pre>}
          </StateView>
        ) : (
          <p role="status">Select a file to view it.</p>
        )}
      </Panel>
    </section>
  );
}
