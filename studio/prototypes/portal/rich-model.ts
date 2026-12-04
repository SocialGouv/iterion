// Deterministic UI fixture. No scheduler, agent runtime, auth service or durable receipt.
export type Field = { key: string; label: string; kind: "text" | "textarea" | "number" | "select"; options?: { value: string; label: string }[]; help?: string; weekly?: boolean; detailed?: boolean; group?: string };
export const configGroups = [{ id: "mission", title: "Mission et fonctionnement", detailed: false }, { id: "delivery", title: "Diffusion du rapport", detailed: true }];
export const configFields: Field[] = [
  { key: "name", label: "Nom du bot", kind: "text", help: "Le nom visible par votre équipe." },
  { key: "mission", label: "Mission du bot", kind: "textarea" },
  { key: "cadence", label: "Fréquence", kind: "select", options: [{ value: "daily", label: "Chaque jour" }, { value: "weekly", label: "Chaque semaine" }] },
  { key: "day", label: "Jour de publication", kind: "select", weekly: true, options: [{ value: "monday", label: "Lundi" }, { value: "friday", label: "Vendredi" }] },
  { key: "budget", label: "Budget journalier (€)", kind: "number", help: "Budget de démonstration ; aucun modèle facturé." },
  { key: "threshold", label: "Alerte à partir de (€)", kind: "number", help: "Doit rester inférieure ou égale au budget." },
  { key: "delivery", label: "Destination du rapport", kind: "select", detailed: true, group: "delivery", options: [{ value: "inbox", label: "Boîte de réception" }, { value: "review", label: "Espace de relecture" }] },
  { key: "style", label: "Style de synthèse", kind: "select", detailed: true, group: "delivery", options: [{ value: "brief", label: "Note courte" }, { value: "analysis", label: "Analyse détaillée" }] },
];
const defaults: Record<string, string> = { name: "Vigie", mission: "Repérer les usages émergents et préparer une synthèse sourcée.", cadence: "daily", day: "monday", budget: "30", threshold: "24", delivery: "review", style: "brief" };
export type Agent = { id: string; name: string; role: string; status: "running" | "waiting" | "paused"; progress: number; cost: number; revision: number };
export const statusLabels = { running: "En activité", waiting: "À valider", paused: "En pause" };
const initialAgents: Agent[] = [
  { id: "watch", name: "Vigie", role: "Collecter les sources", status: "running", progress: 64, cost: 8.4, revision: 1 },
  { id: "editor", name: "Plume", role: "Faire relire la synthèse", status: "waiting", progress: 92, cost: 12.6, revision: 1 },
  { id: "verify", name: "Vérif", role: "Vérifier les références", status: "paused", progress: 35, cost: 3.2, revision: 1 },
];
export type Command = "save" | "reload" | "select" | "request" | "confirm" | "cancel";
export function configErrors(draft: Record<string, string>) {
  const errors: Record<string, string> = {};
  if (!(draft.name ?? "").trim()) errors.name = "Donnez un nom au bot.";
  if ((draft.mission ?? "").trim().length < 12) errors.mission = "Décrivez la mission en au moins 12 caractères.";
  const budget = Number(draft.budget), threshold = Number(draft.threshold);
  if (!(draft.budget ?? "").trim() || !Number.isFinite(budget) || budget <= 0) errors.budget = "Le budget doit être un nombre positif.";
  if (!(draft.threshold ?? "").trim() || !Number.isFinite(threshold) || threshold < 0 || threshold > budget) errors.threshold = "Le seuil doit être compris entre 0 et le budget.";
  for (const field of configFields) if (field.options && !field.options.some(option => option.value === draft[field.key])) errors[field.key] = "Choisissez une valeur proposée.";
  return errors;
}
export function createRichModel() {
  let state = { draft: { ...defaults }, saved: { ...defaults }, revision: 1, baseRevision: 1,
    agents: initialAgents.map(agent => ({ ...agent })), query: "", filter: "all", sort: "name", detailed: true,
    readOnly: false, offline: false, failNext: false, selectedId: "", ticks: 0,
    pending: null as { id: string; revision: number; kind: string } | null,
    error: "", notice: "Prêt pour vos modifications.", journal: [] as string[] };
  const listeners = new Set<() => void>();
  const project = () => {
    const errors = configErrors(state.draft);
    const dirty = JSON.stringify(state.draft) !== JSON.stringify(state.saved);
    const rows = state.agents.filter(agent => (state.filter === "all" || agent.status === state.filter) && `${agent.name} ${agent.role}`.toLowerCase().includes(state.query.toLowerCase()))
      .sort((a, b) => state.sort === "cost" ? b.cost - a.cost : a.name.localeCompare(b.name)).map(agent => ({ ...agent,
        statusLabel: statusLabels[agent.status], costLabel: `${agent.cost.toFixed(2)} €`, progressLabel: `${agent.progress} %`, humanLabel: agent.status === "waiting" ? "Relecture attendue" : "Aucune action requise",
        actionLabel: agent.status === "running" ? `Mettre ${agent.name} en pause` : agent.status === "paused" ? `Reprendre ${agent.name}` : `Approuver ${agent.name}`,
        actionKind: agent.status === "running" ? "pause" : agent.status === "paused" ? "resume" : "approve", detailLabel: `Voir ${agent.name}` }));
    const selected = state.agents.find(agent => agent.id === state.selectedId);
    const pending = state.agents.find(agent => agent.id === state.pending?.id);
    return { ...state, errors, dirty, canSave: dirty && !state.readOnly && Object.keys(errors).length === 0, rows,
      weekly: state.draft.cadence === "weekly", hasSelection: !!selected, hasPending: !!pending, empty: rows.length === 0,
      configStatus: `Version ${state.revision} · ${dirty ? "Modifications non enregistrées" : "Configuration enregistrée"}`,
      activeCount: String(state.agents.filter(agent => agent.status === "running").length), waitingCount: String(state.agents.filter(agent => agent.status === "waiting").length),
      totalCost: `${state.agents.reduce((sum, agent) => sum + agent.cost, 0).toFixed(2)} €`,
      selectedTitle: selected ? `${selected.name} · ${statusLabels[selected.status]}` : "Détail",
      selectedBody: selected ? `${selected.role}. Avancement ${selected.progress} %. Coût simulé ${selected.cost.toFixed(2)} €. Révision ${selected.revision}.` : "",
      pendingText: pending ? `Confirmer ${state.pending?.kind} pour ${pending.name} ? La révision sera vérifiée avant tout effet.` : "" };
  };
  let snapshot = project();
  const publish = () => { snapshot = project(); listeners.forEach(fn => fn()); };
  const reject = (reason: string) => { state = { ...state, error: reason, journal: [...state.journal, `Refus : ${reason}`] }; publish(); return false; };
  const writable = () => {
    if (state.readOnly) return reject("Droits révoqués : action refusée.");
    if (state.offline || state.failNext) { state = { ...state, failNext: false }; return reject("Transmission échouée. Vos modifications sont conservées."); }
    return true;
  };
  const accepted = (message: string) => { state = { ...state, error: "", notice: message, journal: [...state.journal, message] }; publish(); return true; };
  return {
    getSnapshot: () => snapshot,
    subscribe(fn: () => void) { listeners.add(fn); return () => { listeners.delete(fn); }; },
    set(path: string, value: unknown) {
      if (typeof value !== "string") return reject("Valeur d’interface invalide.");
      const key = path.slice("/draft/".length);
      if (path.startsWith("/draft/") && configFields.some(field => field.key === key)) {
        if (state.readOnly) return reject("Droits révoqués : modification refusée.");
        state = { ...state, draft: { ...state.draft, [key]: value }, error: "" };
      } else if (path === "/query") state = { ...state, query: value };
      else if (path === "/filter" && ["all", "running", "waiting", "paused"].includes(value)) state = { ...state, filter: value };
      else if (path === "/sort" && ["name", "cost"].includes(value)) state = { ...state, sort: value };
      else return reject("Chemin d’interface non autorisé.");
      publish(); return true;
    },
    command(action: string, params: Record<string, unknown> = {}) {
      if (action === "cancel") { state = { ...state, pending: null }; publish(); return true; }
      if (action === "select") {
        if (typeof params.id !== "string" || !state.agents.some(agent => agent.id === params.id)) return reject("Agent inconnu.");
        state = { ...state, selectedId: params.id }; publish(); return true;
      }
      if (action === "reload") { state = { ...state, draft: { ...state.saved }, baseRevision: state.revision }; return accepted("Version actuelle chargée ; brouillon remplacé."); }
      if (!["save", "request", "confirm"].includes(action)) return reject("Commande non autorisée.");
      if (!writable()) return false;
      if (action === "save") {
        if (Object.keys(configErrors(state.draft)).length) return reject("Configuration invalide : corrigez les champs signalés.");
        if (state.baseRevision !== state.revision) return reject("Conflit de version : une autre personne a modifié la configuration. Rechargez la version actuelle.");
        if (!snapshot.dirty) return reject("Aucune modification à enregistrer.");
        state = { ...state, saved: { ...state.draft }, revision: state.revision + 1, baseRevision: state.revision + 1 };
        return accepted("Configuration enregistrée dans la simulation.");
      }
      const receipt = action === "request" ? params : state.pending;
      const agent = state.agents.find(row => row.id === receipt?.id);
      const expected = agent?.status === "running" ? "pause" : agent?.status === "paused" ? "resume" : "approve";
      if (!agent || receipt?.revision !== agent.revision || receipt?.kind !== expected) {
        state = { ...state, pending: null }; return reject("Action obsolète : l’agent a changé. Vérifiez son nouvel état.");
      }
      if (action === "request") { state = { ...state, pending: { id: agent.id, revision: agent.revision, kind: expected } }; publish(); return true; }
      state = { ...state, agents: state.agents.map(row => row.id === agent.id ? { ...row, status: expected === "pause" ? "paused" : "running", revision: row.revision + 1 } : row), pending: null };
      return accepted(`${expected} accepté pour ${agent.name}.`);
    },
    probe(kind: "offline" | "failure" | "revoke" | "remoteConfig" | "push" | "layout") {
      if (kind === "offline") state = { ...state, offline: !state.offline };
      if (kind === "failure") state = { ...state, failNext: true };
      if (kind === "revoke") state = { ...state, readOnly: !state.readOnly };
      if (kind === "layout") state = { ...state, detailed: !state.detailed };
      if (kind === "remoteConfig") state = { ...state, saved: { ...state.saved, name: "Vigie · mise à jour distante" }, revision: state.revision + 1 };
      if (kind === "push") state = { ...state, ticks: state.ticks + 1, agents: state.agents.map(agent => ({ ...agent, progress: Math.min(100, agent.progress + 3), cost: agent.cost + 0.5, revision: agent.revision + 1 })) };
      publish();
    },
  };
}
export type RichModel = ReturnType<typeof createRichModel>;
export type RichView = ReturnType<RichModel["getSnapshot"]>;
export type RichProps = { model: RichModel; view: RichView; page: "config" | "team" };
export const filterFields: Field[] = [
  { key: "query", label: "Rechercher un agent", kind: "text" },
  { key: "filter", label: "État des agents", kind: "select", options: [{ value: "all", label: "Tous les états" }, ...Object.entries(statusLabels).map(([value, label]) => ({ value, label }))] },
  { key: "sort", label: "Trier les agents", kind: "select", options: [{ value: "name", label: "Nom" }, { value: "cost", label: "Coût décroissant" }] },
];
