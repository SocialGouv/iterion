import { WizardForm } from "@/components/ui/WizardForm";
import { Button } from "@/components/ui/Button";
import { formSpec, type SurfaceProps } from "./scenario";

export default function NativeSurface({ scenario, state }: SurfaceProps) {
  if (state.phase === "parameters") return <WizardForm spec={formSpec} mode="flat" onSubmit={answers => scenario.parameters(answers)} />;
  if (state.phase === "approval") return <section><h2>Validation du rapport</h2><p>Le rapport est prêt pour {state.answers?.audience}.</p><Button onClick={() => scenario.approve()}>Approuver le rapport</Button></section>;
  return null;
}
