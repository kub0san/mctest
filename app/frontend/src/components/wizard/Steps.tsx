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
      style={{ display: "flex", flexWrap: "wrap", gap: "0.4rem", listStyle: "none", padding: 0 }}
    >
      {steps.map((label, i) => (
        <li
          key={label}
          aria-current={i === current ? "step" : undefined}
          data-state={i === current ? "current" : i < current ? "done" : "todo"}
          style={{
            border: "1px solid #253052",
            borderRadius: 4,
            padding: "0.2rem 0.5rem",
            color: i === current ? "#8fd3ff" : i < current ? "#7f8bb5" : "#4a5375",
            background: i === current ? "#17203b" : "transparent",
          }}
        >
          {i + 1}. {label}
        </li>
      ))}
    </ol>
  );
}
