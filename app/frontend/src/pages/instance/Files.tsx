// Files: read-only browse and content viewer for an instance's server root.
// The daemon exposes only GET list/content, so this tab never offers a
// destructive control: navigation is the whole surface.

import { useEffect, useState } from "react";
import type { Client } from "../../api/client";
import type { FileContent, FileEntry, FileList } from "../../api/types";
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
    <section>
      <h2>Files</h2>
      <p>
        <button onClick={() => setPath(parentPath(path))} disabled={!path}>
          Up
        </button>{" "}
        <span data-testid="files-path">{path || "."}</span>{" "}
        <span role="note">read-only</span>
      </p>
      <StateView state={listState} label="files">
        {(list) =>
          list.entries.length === 0 ? (
            <p role="status">Empty directory.</p>
          ) : (
            <ul>
              {list.entries.map((entry) => (
                <li key={entry.name}>
                  <button data-testid={`file-entry-${entry.name}`} onClick={() => open(entry)}>
                    {entry.dir ? "📁" : "📄"} {entry.name}
                    {entry.dir ? "/" : ` (${entry.size} B)`}
                  </button>
                </li>
              ))}
            </ul>
          )
        }
      </StateView>
      <h3>Content</h3>
      {fileState ? (
        <StateView state={fileState} label="file content">
          {(file) => <pre data-testid="file-content">{file.content}</pre>}
        </StateView>
      ) : (
        <p role="status">Select a file to view it.</p>
      )}
    </section>
  );
}
