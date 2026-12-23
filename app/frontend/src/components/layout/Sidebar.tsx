// Sidebar: brand, the primary create action, destination nav and the
// connection status footer.

import { Boxes, Plus } from "lucide-react";
import type { NavId, NavItem } from "../../app/navigation";
import { Button } from "../ui/Button";
import type { BadgeTone } from "../ui/StatusBadge";

export interface SidebarProps {
  items: NavItem[];
  activeId: NavId;
  onNavigate: (id: NavId) => void;
  onCreateInstance: () => void;
  connection: { label: string; tone: BadgeTone };
}

export function Sidebar({
  items,
  activeId,
  onNavigate,
  onCreateInstance,
  connection,
}: SidebarProps) {
  return (
    <aside className="app-sidebar">
      <div className="sidebar-brand">
        <span className="sidebar-brand-icon">
          <Boxes size={16} aria-hidden="true" />
        </span>
        <div>
          <div className="sidebar-brand-name">mctest</div>
          <div className="sidebar-brand-sub">desktop</div>
        </div>
      </div>

      <div className="sidebar-create">
        <Button variant="primary" onClick={onCreateInstance}>
          <Plus size={15} aria-hidden="true" />
          Create instance
        </Button>
      </div>

      <nav aria-label="Primary">
        <ul className="nav-list">
          {items.map((item) => {
            const Icon = item.icon;
            const active = item.id === activeId;
            return (
              <li key={item.id}>
                <button
                  type="button"
                  className={`nav-item${active ? " is-active" : ""}`}
                  aria-current={active ? "page" : undefined}
                  onClick={() => onNavigate(item.id)}
                >
                  <Icon size={16} aria-hidden="true" />
                  {item.label}
                </button>
              </li>
            );
          })}
        </ul>
      </nav>

      <div className="sidebar-footer">
        <div className="connection">
          <span className={`connection-dot tone-${connection.tone}`} aria-hidden="true" />
          <span className="connection-label">{connection.label}</span>
        </div>
      </div>
    </aside>
  );
}
