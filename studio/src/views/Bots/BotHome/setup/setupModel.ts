import {
  type BotSetup,
  SETUP_STEP_ORDER,
  type SetupState,
  type SetupStepID,
  stepSettled,
} from "@/api/botSetup";

export const STEP_TITLES: Record<SetupStepID, string> = {
  source: "Source",
  repositories: "Repositories",
  triggers: "Triggers",
  secrets: "Secrets",
  funding: "Funding",
  first_run: "First run",
};

/** ?step=none: the operator closed every step. */
export const NO_STEP = "none";

export function isSetupStepID(v: string | null | undefined): v is SetupStepID {
  return !!v && (SETUP_STEP_ORDER as string[]).includes(v);
}

/**
 * The step shown open: the one ?step= names, else the first step that needs
 * the operator, else none. One step is open at a time.
 */
export function openStepFor(setup: BotSetup, explicit: string | null): SetupStepID | null {
  if (explicit === NO_STEP) return null;
  if (isSetupStepID(explicit)) return explicit;
  return SETUP_STEP_ORDER.find((id) => !stepSettled(setup[id].state)) ?? null;
}

/** Every step settled: the card collapses to "Setup complete". */
export function setupComplete(setup: BotSetup): boolean {
  return SETUP_STEP_ORDER.every((id) => stepSettled(setup[id].state));
}

export const STATE_META: Record<
  SetupState,
  { glyph: string; label: string; className: string }
> = {
  ok: { glyph: "✓", label: "Done", className: "text-success-fg" },
  attention: { glyph: "!", label: "Needs attention", className: "text-warning-fg" },
  missing: { glyph: "✗", label: "Missing", className: "text-danger" },
  unknown: { glyph: "?", label: "Could not be checked", className: "text-warning-fg" },
  "n/a": { glyph: "–", label: "Not applicable", className: "text-fg-muted" },
};
