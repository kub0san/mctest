// StatusBadge: turns an instance or operation state into a tone and a label.
// Unknown states keep their raw value with a neutral tone rather than hiding.

export type BadgeTone = "neutral" | "info" | "success" | "warning" | "danger";

interface StatusDescriptor {
  tone: BadgeTone;
  label: string;
}

const STATUS: Record<string, StatusDescriptor> = {
  // instance states
  ready: { tone: "success", label: "Ready" },
  starting: { tone: "info", label: "Starting" },
  provisioning: { tone: "info", label: "Provisioning" },
  stopping: { tone: "warning", label: "Stopping" },
  stopped: { tone: "neutral", label: "Stopped" },
  failed: { tone: "danger", label: "Failed" },
  // operation states
  queued: { tone: "neutral", label: "Queued" },
  running: { tone: "info", label: "Running" },
  succeeded: { tone: "success", label: "Succeeded" },
  // daemon states
  stale: { tone: "warning", label: "Stale" },
  error: { tone: "danger", label: "Error" },
};

export interface StatusBadgeProps {
  state: string;
  /** Overrides the mapped label. */
  label?: string;
  /** Overrides the mapped tone. */
  tone?: BadgeTone;
}

export function StatusBadge({ state, label, tone }: StatusBadgeProps) {
  const mapped = STATUS[state.toLowerCase()] ?? { tone: "neutral" as const, label: state };
  return (
    <span className={`status-badge tone-${tone ?? mapped.tone}`}>{label ?? mapped.label}</span>
  );
}
