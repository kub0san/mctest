// Topbar: the page title, an optional back affordance and a right-side slot
// for status or page actions.

import { ChevronLeft } from "lucide-react";
import type { ReactNode } from "react";
import { Button } from "../ui/Button";

export interface TopbarProps {
  title: ReactNode;
  back?: { label: string; onClick: () => void };
  actions?: ReactNode;
}

export function Topbar({ title, back, actions }: TopbarProps) {
  return (
    <header className="app-topbar">
      {back && (
        <Button variant="ghost" size="sm" onClick={back.onClick}>
          <ChevronLeft size={15} aria-hidden="true" />
          {back.label}
        </Button>
      )}
      <div className="topbar-title">
        <h1>{title}</h1>
      </div>
      {actions !== undefined && <div className="topbar-actions">{actions}</div>}
    </header>
  );
}
