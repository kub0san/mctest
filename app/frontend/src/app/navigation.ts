// Navigation model for the app shell. Destinations only: actions such as
// "Create instance" live in the Sidebar, not here.

import {
  Activity,
  FolderKanban,
  Layers,
  LayoutDashboard,
  Server,
  Settings,
  type LucideIcon,
} from "lucide-react";

export type NavId = "overview" | "instances" | "projects" | "baselines" | "activity" | "system";

export interface NavItem {
  id: NavId;
  label: string;
  icon: LucideIcon;
}

export const NAV_ITEMS: NavItem[] = [
  { id: "overview", label: "Overview", icon: LayoutDashboard },
  { id: "instances", label: "Instances", icon: Server },
  { id: "projects", label: "Projects", icon: FolderKanban },
  { id: "baselines", label: "Baselines", icon: Layers },
  { id: "activity", label: "Activity", icon: Activity },
  { id: "system", label: "System", icon: Settings },
];
