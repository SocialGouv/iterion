import type { RunEvent, WireWorkflow } from "@/api/runs";
import { messagesFromEvents } from "@/lib/runChat/messagesFromEvents";
import { irKindResolver } from "@/lib/runChat/nodeKindResolver";
import type { FormSpec, FormAnswer } from "@/lib/whats-next/questionForm";

// Test double only. No agent, upload endpoint, server persistence or billing.
// The event folder and presentation components are the production ones.
const workflow: WireWorkflow = {
  name: "veille-p0", entry: "analyse", edges: [],
  nodes: [{ id: "analyse", kind: "agent" }, { id: "parametres", kind: "human" }, { id: "rapport", kind: "agent" }],
};
const resolver = irKindResolver(workflow);
export const formSpec: FormSpec = {
  mode: "flat", submitLabel: "Préparer le rapport",
  questions: [
    { id: "audience", label: "Public du rapport", kind: "select", required: true,
      options: [{ value: "equipe", label: "Équipe" }, { value: "direction", label: "Direction" }] },
    { id: "angle", label: "Angle de la veille", kind: "free_text", required: true, rows: 1 },
  ],
};
export type Phase = "ready" | "streaming" | "parameters" | "approval" | "done";
export type Snapshot = {
  events: RunEvent[]; phase: Phase; file: { name: string; bytes: number } | null;
  error: string | null; offline: boolean; failNext: boolean;
  commands: { kind: string; accepted: boolean; detail: string }[];
  answers: FormAnswer | null;
};
export function createScenario() {
  let state: Snapshot = { events: [], phase: "ready", file: null, error: null,
    offline: false, failNext: false, commands: [], answers: null };
  const listeners = new Set<() => void>();
  let timers: ReturnType<typeof setTimeout>[] = [];
  const publish = (next: Partial<Snapshot>) => {
    state = { ...state, ...next };
    listeners.forEach(fn => fn());
  };
  const event = (type: RunEvent["type"], node: string, data: Record<string, unknown>) => {
    // Same typed event union as Studio; this fixture pairs literal event kinds/data.
    const row = { seq: state.events.length + 1, timestamp: new Date().toISOString(),
      type, run_id: "prototype-veille", node_id: node, data } as RunEvent;
    publish({ events: [...state.events, row] });
  };
  const record = (kind: string, accepted: boolean, detail: string) => {
    publish({ commands: [...state.commands, { kind, accepted, detail }] });
  };
  const gate = (kind: string, expected: Phase) => {
    if (state.phase !== expected) { record(kind, false, "action obsolète"); return false; }
    if (state.offline || state.failNext) {
      publish({ error: "Transmission simulée échouée. Réessayez la même action.", failNext: false });
      record(kind, false, "transport indisponible"); return false;
    }
    publish({ error: null }); return true;
  };
  return {
    subscribe(fn: () => void) { listeners.add(fn); return () => { listeners.delete(fn); }; },
    getSnapshot: () => state,
    messages: () => messagesFromEvents({ resolver, events: state.events, snapshot: null }),
    stage(file: File | null) { publish({ file: file ? { name: file.name, bytes: file.size } : null }); },
    toggleOffline() { publish({ offline: !state.offline }); },
    failNext() { publish({ failNext: true }); },
    start(text: string) {
      if (!text.trim() || !state.file) { publish({ error: "Ajoutez un fichier et une mission." }); return false; }
      if (!gate("mission", "ready")) return false;
      record("mission", true, text);
      event("user_message_queued", "analyse", { id: "mission-1", text });
      event("node_started", "analyse", { iteration: 0 });
      event("assistant_text", "analyse", { text: "Lecture du document de référence…", iteration: 0 });
      publish({ phase: "streaming" });
      timers.push(setTimeout(() => event("assistant_text", "analyse", { text: "Trois thèmes repérés : usages, risques et prochaines étapes.", iteration: 0 }), 350));
      timers.push(setTimeout(() => {
        event("node_finished", "analyse", { output: { text: "Précisons le destinataire et l’angle du rapport." } });
        event("human_input_requested", "parametres", { iteration: 0 });
        publish({ phase: "parameters" });
      }, 750));
      return true;
    },
    parameters(answers: FormAnswer) {
      if (!["equipe", "direction"].includes(String(answers.audience)) || typeof answers.angle !== "string" || !answers.angle.trim()) {
        publish({ error: "Le public et l’angle sont obligatoires." }); return;
      }
      if (!gate("parametres", "parameters")) return;
      record("parametres", true, JSON.stringify(answers));
      event("human_answers_recorded", "parametres", { iteration: 0, answers });
      event("node_started", "rapport", { iteration: 0 });
      event("node_finished", "rapport", { output: { text: `## Rapport de veille\n\nPublic : **${answers.audience}**\n\nAngle : ${answers.angle}\n\n1. Cartographier les usages.\n2. Tester un périmètre réduit.\n3. Mesurer les résultats.\n\n_Source : document joint (contenu de démonstration)._` } });
      publish({ phase: "approval", answers: { ...answers } });
    },
    approve() {
      if (!gate("approbation", "approval")) return;
      record("approbation", true, "rapport validé");
      publish({ phase: "done" });
    },
    dispose() { timers.forEach(clearTimeout); timers = []; listeners.clear(); },
  };
}
export type Scenario = ReturnType<typeof createScenario>;
export type ChatProps = { scenario: Scenario; state: Snapshot };
export type SurfaceProps = ChatProps;
