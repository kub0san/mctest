// Panel: a titled surface. The header (title + actions) is optional so the
// same primitive covers bare content wells.

import type { HTMLAttributes, ReactNode } from "react";

export interface PanelProps extends Omit<HTMLAttributes<HTMLDivElement>, "title"> {
  title?: ReactNode;
  actions?: ReactNode;
  children: ReactNode;
}

export function Panel({ title, actions, children, className, ...rest }: PanelProps) {
  const hasHeader = title !== undefined || actions !== undefined;
  return (
    <section className={`panel ${className ?? ""}`} {...rest}>
      {hasHeader && (
        <header className="panel-header">
          {title !== undefined && <h2 className="panel-title">{title}</h2>}
          {actions !== undefined && <div className="panel-actions">{actions}</div>}
        </header>
      )}
      <div className="panel-body">{children}</div>
    </section>
  );
}
