import { useMemo, useState } from "react";
import { getByPath, type Spec, type StateStore } from "@json-render/core";
import { ActionProvider, StateProvider, VisibilityProvider, Renderer, defineRegistry, useBoundProp } from "@json-render/react";
import { Button } from "@/components/ui/Button";
import { Badge } from "@/components/ui/Badge";
import { Textarea } from "@/components/ui/Textarea";
import { Table, THead, Th, TBody, Tr, Td } from "@/components/ui/Table";
import { Panel, Metric, RichField } from "./rich-controls";
import { buildRichSpec, richCatalog, validateRichSpec } from "./rich-spec";
import type { RichProps } from "./rich-model";

export default function RichJson({ model, page }: RichProps) {
  const [spec, setSpec] = useState(() => buildRichSpec(page));
  const [source, setSource] = useState(() => JSON.stringify(spec, null, 2));
  const [error, setError] = useState("");
  const store = useMemo((): StateStore => ({
    getSnapshot: model.getSnapshot, subscribe: model.subscribe,
    get: path => getByPath(model.getSnapshot(), path),
    set: (path, value) => { model.set(path, value); },
    update: updates => { Object.entries(updates).forEach(([path, value]) => model.set(path, value)); },
  }), [model]);
  const { registry, handlers } = useMemo(() => defineRegistry(richCatalog, {
    components: {
      Stack: ({ props, children }) => <div className={`rich-${props.layout}`}>{children}</div>,
      Panel: ({ props, children }) => <Panel title={props.title}>{children}</Panel>,
      Metric: ({ props }) => <Metric {...props} />,
      Text: ({ props }) => props.secondary ? <small className="agent-role">{props.text}</small> : <p>{props.text}</p>,
      Field: function Field({ props, bindings }) {
        const [value, setValue] = useBoundProp(props.value, bindings?.value);
        return <RichField field={{ ...props, key: props.id }} value={value ?? ""} disabled={props.disabled} error={props.error} onChange={setValue} />;
      },
      Action: ({ props, emit }) => <Button variant={props.primary ? "primary" : "secondary"} disabled={props.disabled} onClick={() => emit("press")}>{props.label}</Button>,
      Badge: ({ props }) => <Badge size="md">{props.text}</Badge>,
      Table: ({ props, children }) => <Table caption={props.caption}>{children}</Table>,
      Head: ({ children }) => <THead>{children}</THead>, Header: ({ props }) => <Th>{props.text}</Th>,
      Body: ({ children }) => <TBody>{children}</TBody>, Row: ({ children }) => <Tr>{children}</Tr>, Cell: ({ children }) => <Td>{children}</Td>,
    },
    actions: {
      save: async () => { model.command("save"); }, reload: async () => { model.command("reload"); },
      select: async params => { model.command("select", params); }, request: async params => { model.command("request", params); },
      confirm: async () => { model.command("confirm"); }, cancel: async () => { model.command("cancel"); },
    },
  }), [model]);
  const invalid = validateRichSpec(spec);
  return <>
    {invalid ? <p role="alert">{invalid}</p> : <StateProvider store={store}><VisibilityProvider><ActionProvider handlers={handlers(() => undefined, model.getSnapshot)}><Renderer spec={spec} registry={registry} /></ActionProvider></VisibilityProvider></StateProvider>}
    <details className="spec-editor"><summary>Explorer la composition JSON</summary><p>Modifier la présentation utilise le même catalogue et les mêmes commandes. Les règles métier restent dans le driver du banc.</p>
      <label htmlFor="rich-spec">Spécification JSON</label><Textarea id="rich-spec" value={source} onChange={event => setSource(event.target.value)} rows={12} spellCheck={false} />
      <Button onClick={() => {
        try { const next: unknown = JSON.parse(source); const problem = validateRichSpec(next); if (problem) { setError(problem); return; } setSpec(next as Spec); setError(""); }
        catch { setError("JSON invalide."); }
      }}>Appliquer la composition</Button>{error && <p role="alert">Composition refusée : {error}</p>}
    </details>
  </>;
}
