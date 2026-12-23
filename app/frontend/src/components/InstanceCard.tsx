// One instance card: state, owner, ports, heap and uptime. It renders props
// only; the Instances page owns fetching and filtering.

import type { Slot } from "../api/types";

export interface InstancePorts {
  game: number;
  devMCP: number;
  paperWS: number;
}

/** InstanceCardProps is the card contract produced by this component. */
export interface InstanceCardProps {
  id: string;
  state: string;
  owner: string;
  ports: InstancePorts;
  heapMB: number;
  uptime: string;
  /** Optional: clicking the card navigates to the instance detail view. */
  onSelect?: () => void;
}

export function portsOf(slot: Slot): InstancePorts {
  return { game: slot.Game, devMCP: slot.DevMCP, paperWS: slot.PaperWS };
}

/** lifecycleActions is the state gate for start/stop/restart controls. */
export function lifecycleActions(state: string): {
  start: boolean;
  stop: boolean;
  restart: boolean;
} {
  switch (state.toUpperCase()) {
    case "READY":
      return { start: false, stop: true, restart: true };
    case "STOPPED":
    case "FAILED":
      return { start: true, stop: false, restart: false };
    default:
      return { start: false, stop: false, restart: false };
  }
}

// shortcut: the API exposes no process start time, so uptime is approximated
// from LastActivity; upgrade when instance state carries a StartedAt.
export function formatUptime(lastActivity: string, now = Date.now()): string {
  const ms = now - Date.parse(lastActivity);
  if (!lastActivity || !Number.isFinite(ms) || ms < 0) return "unknown";
  const minutes = Math.floor(ms / 60_000);
  const hours = Math.floor(minutes / 60);
  if (hours > 0) return `${hours}h ${minutes % 60}m`;
  return `${minutes}m`;
}

export function InstanceCard({ id, state, owner, ports, heapMB, uptime, onSelect }: InstanceCardProps) {
  return (
    <article
      data-testid="instance-card"
      onClick={onSelect}
      role="button"
      tabIndex={0}
      onKeyDown={(e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); onSelect?.(); } }}
      style={{
        border: "1px solid #253052",
        borderRadius: 6,
        padding: "0.75rem 1rem",
        margin: "0.5rem 0",
        background: "#0b0f1d",
        cursor: onSelect ? "pointer" : "default",
      }}
    >
      <strong data-testid="instance-state" style={{ color: "#8fd3ff" }}>
        {state}
      </strong>
      <div>{owner}</div>
      <div data-testid="instance-ports">
        ports: game {ports.game}, mcp {ports.devMCP}, ws {ports.paperWS}
      </div>
      <div data-testid="instance-heap">{heapMB} MB</div>
      <div data-testid="instance-uptime" style={{ color: "#7f8bb5" }}>
        uptime {uptime}
      </div>
    </article>
  );
}
