// EmptyState: the "nothing here yet" surface, with an optional icon and action.

import type { LucideIcon } from "lucide-react";
import type { ReactNode } from "react";

export interface EmptyStateProps {
  icon?: LucideIcon;
  title: ReactNode;
  description?: ReactNode;
  action?: ReactNode;
}

export function EmptyState({ icon: Icon, title, description, action }: EmptyStateProps) {
  return (
    <div className="empty-state">
      {Icon && (
        <div className="empty-state-icon">
          <Icon size={20} aria-hidden="true" />
        </div>
      )}
      <h3 className="empty-state-title">{title}</h3>
      {description !== undefined && <p className="empty-state-description">{description}</p>}
      {action !== undefined && <div className="empty-state-action">{action}</div>}
    </div>
  );
}
