// Steps is the wizard's ordered progress rail: one item per step, the current
// one marked aria-current="step". The wizard owns the order; this component
// only renders it.

export const WIZARD_STEPS = [
  "Software",
  "Version",
  "Channel",
  "Java",
  "Memory",
  "Port",
  "Plugin sets",
  "World source",
  "Lifetime",
  "Review",
] as const;

export type WizardStep = (typeof WIZARD_STEPS)[number];

export interface StepsProps {
  steps: readonly string[];
  current: number;
}

export function Steps({ steps, current }: StepsProps) {
  return (
    <ol
      data-testid="wizard-steps"
      className="tab-bar"
      style={{ listStyle: "none", padding: 0 }}
    >
      {steps.map((label, i) => (
        <li
          key={label}
          aria-current={i === current ? "step" : undefined}
          data-state={i === current ? "current" : i < current ? "done" : "todo"}
          className={`tab${i === current ? " is-active" : ""}`}
        >
          {i + 1}. {label}
        </li>
      ))}
    </ol>
  );
}
