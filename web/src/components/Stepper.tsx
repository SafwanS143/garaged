import { Icon } from "./Icon";
import { minutesLabel } from "../logic";

export function Stepper(p: {
  label: string;
  hint: string;
  value: number;
  downLabel: string;
  upLabel: string;
  canDown: boolean;
  canUp: boolean;
  onStep: (dir: 1 | -1) => void;
}) {
  return (
    <div class="row" style={{ alignItems: "center" }}>
      <span class="grow">
        <span class="name">{p.label}</span>
        <span class="sub">{p.hint}</span>
      </span>
      <span class="stepper">
        <button type="button" aria-label={p.downLabel} disabled={!p.canDown} onClick={() => p.onStep(-1)}>
          <Icon name="minus" size={18} width={2.4} />
        </button>
        <output aria-live="polite">{minutesLabel(p.value)}</output>
        <button type="button" aria-label={p.upLabel} disabled={!p.canUp} onClick={() => p.onStep(1)}>
          <Icon name="plus" size={18} width={2.4} />
        </button>
      </span>
    </div>
  );
}
