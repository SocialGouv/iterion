import { defineCatalog, type Spec } from "@json-render/core";
import { schema } from "@json-render/react/schema";
import { z } from "zod";
import { configFields, configGroups, filterFields, type Field } from "./rich-model";

const text = z.string();
export const richCatalog = defineCatalog(schema, {
  components: {
    Stack: { props: z.object({ layout: z.enum(["stack", "fields", "filters", "metrics", "actions"]) }), slots: ["default"] },
    Panel: { props: z.object({ title: text }), slots: ["default"] },
    Metric: { props: z.object({ label: text, value: text }) },
    Text: { props: z.object({ text, secondary: z.boolean() }) },
    Field: { props: z.object({ id: text, label: text, kind: z.enum(["text", "textarea", "number", "select"]), value: text, disabled: z.boolean(), error: text, help: text, options: z.array(z.object({ value: text, label: text })) }) },
    Action: { props: z.object({ label: text, disabled: z.boolean(), primary: z.boolean() }) },
    Badge: { props: z.object({ text }) },
    Table: { props: z.object({ caption: text }), slots: ["default"] },
    Head: { props: z.object({}), slots: ["default"] },
    Header: { props: z.object({ text }) },
    Body: { props: z.object({}), slots: ["default"] },
    Row: { props: z.object({}), slots: ["default"] },
    Cell: { props: z.object({}), slots: ["default"] },
  },
  actions: {
    save: { params: z.object({}) }, reload: { params: z.object({}) },
    select: { params: z.object({ id: text }) }, request: { params: z.object({ id: text, revision: z.number(), kind: z.enum(["pause", "resume", "approve"]) }) },
    confirm: { params: z.object({}) }, cancel: { params: z.object({}) },
  },
});
const state = (path: string) => ({ $state: path });
const item = (path: string) => ({ $item: path });
// A direct $item action parameter means a STATE PATH in json-render 0.23.2.
// A conditional value expression captures the displayed row's value instead.
const rowValue = (path: string) => ({ $cond: true, $then: item(path), $else: null });
type Element = Spec["elements"][string];
export function buildRichSpec(page: "config" | "team"): Spec {
  const elements: Spec["elements"] = {};
  const add = (id: string, type: string, props: Record<string, unknown> = {}, children: string[] = [], extra: Partial<Element> = {}) => { elements[id] = { type, props, children, ...extra }; return id; };
  const action = (id: string, label: unknown, name: string, params = {}, disabled: unknown = false, primary = false) => add(id, "Action", { label, disabled, primary }, [], { on: { press: { action: name, params } } });
  const field = (definition: Field, path: string, config: boolean) => add(`field-${definition.key}`, "Field", {
    id: definition.key, label: definition.label, kind: definition.kind, value: { $bindState: path }, disabled: config ? state("/readOnly") : false,
    error: config ? { $cond: { $state: `/errors/${definition.key}` }, $then: state(`/errors/${definition.key}`), $else: "" } : "", help: definition.help ?? "", options: definition.options ?? [],
  }, [], { visible: definition.weekly ? { $state: "/weekly" } : definition.detailed ? { $state: "/detailed" } : true });
  if (page === "config") {
    for (const group of configGroups) {
      add(`${group.id}-fields`, "Stack", { layout: "fields" }, configFields.filter(definition => (definition.group ?? "mission") === group.id).map(definition => field(definition, `/draft/${definition.key}`, true)));
      add(group.id, "Panel", { title: group.title }, [`${group.id}-fields`], { visible: group.detailed ? { $state: "/detailed" } : true });
    }
    add("config-status", "Text", { text: state("/configStatus"), secondary: false });
    add("config-actions", "Stack", { layout: "actions" }, [action("save", "Enregistrer la configuration", "save", {}, { $cond: { $state: "/canSave" }, $then: false, $else: true }, true), action("reload", "Recharger la version actuelle", "reload")]);
    add("save-panel", "Panel", { title: "Enregistrement" }, ["config-status", "config-actions"]);
    add("root", "Stack", { layout: "stack" }, [...configGroups.map(group => group.id), "save-panel"]);
  } else {
    add("metrics", "Stack", { layout: "metrics" }, ([["active", "Agents actifs", "/activeCount"], ["waiting", "À valider", "/waitingCount"], ["cost", "Coût de la journée", "/totalCost"]] as const).map(([id, label, path]) => add(id, "Metric", { label, value: state(path) })));
    add("filters", "Stack", { layout: "filters" }, filterFields.map(definition => field(definition, `/${definition.key}`, false)));
    add("header", "Head", {}, ["Agent", "État", "Avancement", "Coût", "Intervention humaine", "Actions"].map((label, index) => add(`h-${index}`, "Header", { text: label }, [], { visible: index === 3 || index === 4 ? { $state: "/detailed" } : true })));
    add("name", "Text", { text: item("/name"), secondary: false }); add("role", "Text", { text: item("/role"), secondary: true });
    add("agent", "Cell", {}, ["name", "role"]);
    add("badge", "Badge", { text: item("/statusLabel") }); add("status-cell", "Cell", {}, ["badge"]);
    add("progress", "Text", { text: item("/progressLabel"), secondary: false }); add("progress-cell", "Cell", {}, ["progress"]);
    add("cost-text", "Text", { text: item("/costLabel"), secondary: false }); add("cost-cell", "Cell", {}, ["cost-text"], { visible: { $state: "/detailed" } });
    add("human-text", "Text", { text: item("/humanLabel"), secondary: false }); add("human-cell", "Cell", {}, ["human-text"], { visible: { $state: "/detailed" } });
    add("row-actions", "Stack", { layout: "actions" }, [action("select", item("/detailLabel"), "select", { id: rowValue("/id") }), action("request", item("/actionLabel"), "request", { id: rowValue("/id"), revision: rowValue("/revision"), kind: rowValue("/actionKind") }, state("/readOnly"))]);
    add("actions-cell", "Cell", {}, ["row-actions"]);
    add("row", "Row", {}, ["agent", "status-cell", "progress-cell", "cost-cell", "human-cell", "actions-cell"]);
    add("body", "Body", {}, ["row"], { repeat: { statePath: "/rows", key: "id" } }); add("table", "Table", { caption: "Suivi des agents permanents" }, ["header", "body"]);
    add("empty", "Text", { text: "Aucun agent ne correspond aux filtres.", secondary: false }, [], { visible: { $state: "/empty" } });
    add("team", "Panel", { title: "Équipe de veille" }, ["filters", "table", "empty"]);
    add("detail-text", "Text", { text: state("/selectedBody"), secondary: false }); add("detail", "Panel", { title: state("/selectedTitle") }, ["detail-text"], { visible: { $state: "/hasSelection" } });
    add("confirm-text", "Text", { text: state("/pendingText"), secondary: false });
    add("confirm-actions", "Stack", { layout: "actions" }, [action("confirm", "Confirmer l’action", "confirm", {}, state("/readOnly"), true), action("cancel", "Annuler", "cancel")]);
    add("confirmation", "Panel", { title: "Confirmer l’action" }, ["confirm-text", "confirm-actions"], { visible: { $state: "/hasPending" } });
    add("root", "Stack", { layout: "stack" }, ["metrics", "team", "detail", "confirmation"]);
  }
  return { root: "root", elements };
}

// Small, deliberately restrictive composition boundary for this bench, not a
// claim that catalog.validate alone is an authorization or hostile-JSON sandbox.
export function validateRichSpec(input: unknown): string | null {
  const result = richCatalog.validate(input);
  if (!result.success) return "Structure ou composant hors catalogue.";
  const spec = input as Spec;
  const actions = new Set(["save", "reload", "select", "request", "confirm", "cancel"]);
  const active = new Set<string>(), visited = new Set<string>();
  const walk = (id: string): string | null => {
    if (active.has(id)) return "Cycle de composants refusé.";
    if (visited.has(id)) return null;
    if (!Object.prototype.hasOwnProperty.call(spec.elements, id)) return "Référence de composant absente.";
    const element = spec.elements[id];
    if (!element) return "Référence de composant absente.";
    if (element.watch) return "Les actions automatiques ne sont pas admises dans ce banc.";
    for (const binding of Object.values(element.on ?? {})) {
      if (Array.isArray(binding)) return "Une seule commande par événement est admise dans ce banc.";
      for (const action of [binding]) {
        if (!actions.has(action.action)) return "Action hors catalogue.";
        if (Object.keys(action).some(key => !["action", "params"].includes(key))) return "Chaînage ou effet automatique non admis dans ce banc.";
      }
    }
    active.add(id);
    for (const child of element.children ?? []) { const error = walk(child); if (error) return error; }
    active.delete(id); visited.add(id); return null;
  };
  return walk(spec.root);
}
