// MetricCard: one label/value pair with an optional hint, for dashboard rows.

import type { ReactNode } from "react";

export interface MetricCardProps {
  label: ReactNode;
  value: ReactNode;
  hint?: ReactNode;
}

export function MetricCard({ label, value, hint }: MetricCardProps) {
  return (
    <div className="metric-card">
      <div className="metric-card-label">{label}</div>
      <div className="metric-card-value">{value}</div>
      {hint !== undefined && <div className="metric-card-hint">{hint}</div>}
    </div>
  );
}
