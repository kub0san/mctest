// AppShell: the workstation grid - sidebar on the left, topbar across the
// content column, scrollable content below it.

import type { ReactNode } from "react";

export interface AppShellProps {
  sidebar: ReactNode;
  topbar: ReactNode;
  children: ReactNode;
}

export function AppShell({ sidebar, topbar, children }: AppShellProps) {
  return (
    <div className="app-shell">
      {sidebar}
      {topbar}
      <main className="app-content">{children}</main>
    </div>
  );
}
