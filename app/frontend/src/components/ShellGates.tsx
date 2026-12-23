// ShellGates: the blocking gates the app shell always mounts. Each dialog
// fetches its own status and renders nothing when its gate is open.

import type { Client } from "../api/client";
import { EulaDialog } from "./EulaDialog";
import { RecoveredDialog } from "./RecoveredDialog";

export interface ShellGatesProps {
  client: Client;
  /** From the APIConfig binding's Class: admin may accept/confirm. */
  isAdmin: boolean;
}

export function ShellGates({ client, isAdmin }: ShellGatesProps) {
  return (
    <>
      <EulaDialog client={client} isAdmin={isAdmin} />
      <RecoveredDialog client={client} isAdmin={isAdmin} />
    </>
  );
}
