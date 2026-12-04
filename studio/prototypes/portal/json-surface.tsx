import { useMemo, useState } from "react";
import { defineCatalog, type Spec } from "@json-render/core";
import { schema } from "@json-render/react/schema";
import { ActionProvider, StateProvider, VisibilityProvider, Renderer, defineRegistry, useBoundProp, createStateStore } from "@json-render/react";
import { z } from "zod";
import { Button, Input, Select } from "@/components/ui";
import { formSpec, type SurfaceProps } from "./scenario";

const catalog = defineCatalog(schema, {
  components: {
    Section: { props: z.object({ title: z.string() }), slots: ["default"] },
    Text: { props: z.object({ text: z.string() }) },
    Field: { props: z.object({ id: z.string(), label: z.string(), value: z.string(), options: z.array(z.object({ value: z.string(), label: z.string() })).nullable() }) },
    Button: { props: z.object({ label: z.string() }) },
  },
  actions: { parameters: { params: z.object({}) }, approve: { params: z.object({}) } },
});

export default function JsonSurface({ scenario, state }: SurfaceProps) {
  // Deliberately local, like WizardForm: remount probes expose lost drafts.
  const [store] = useState(() => createStateStore({ audience: "", angle: "" }));
  const { registry, handlers } = useMemo(() => defineRegistry(catalog, {
    components: {
      Section: ({ props, children }) => <section className="surface-fields"><h2>{props.title}</h2>{children}</section>,
      Text: ({ props }) => <p>{props.text}</p>,
      Field: function Field({ props, bindings }) {
        const [value, setValue] = useBoundProp(props.value, bindings?.value);
        return <label className="field-label" htmlFor={`json-${props.id}`}>{props.label}{props.options
          ? <Select id={`json-${props.id}`} value={value ?? ""} onChange={event => setValue(event.target.value)}><option value="">Sélectionner</option>{props.options.map(option => <option key={option.value} value={option.value}>{option.label}</option>)}</Select>
          : <Input id={`json-${props.id}`} value={value ?? ""} onChange={event => setValue(event.target.value)} />}</label>;
      },
      Button: ({ props, emit }) => <Button onClick={() => emit("press")}>{props.label}</Button>,
    },
    actions: {
      parameters: async () => {
        const values = store.getSnapshot();
        scenario.parameters({ audience: String(values.audience ?? ""), angle: String(values.angle ?? "") });
      },
      approve: async () => { scenario.approve(); },
    },
  }), [scenario, store]);
  const spec = useMemo((): Spec | null => {
    if (state.phase === "parameters") return {
      root: "form", elements: {
        form: { type: "Section", props: { title: "Paramètres du rapport" }, children: ["audience", "angle", "send"] },
        ...Object.fromEntries(formSpec.questions.map(question => [question.id, {
          type: "Field", props: { id: question.id, label: question.label, value: { $bindState: `/${question.id}` }, options: question.kind === "select" ? question.options : null }, children: [],
        }])),
        send: { type: "Button", props: { label: formSpec.submitLabel }, children: [], on: { press: { action: "parameters", params: {} } } },
      },
    };
    if (state.phase === "approval") return {
      root: "review", elements: {
        review: { type: "Section", props: { title: "Validation du rapport" }, children: ["summary", "approve"] },
        summary: { type: "Text", props: { text: `Le rapport est prêt pour ${state.answers?.audience}.` }, children: [] },
        approve: { type: "Button", props: { label: "Approuver le rapport" }, children: [], on: { press: { action: "approve", params: {} } } },
      },
    };
    return null;
  }, [state.phase, state.answers]);
  if (!spec) return null;
  const validation = catalog.validate(spec);
  if (!validation.success) return <p role="alert">Surface invalide : {JSON.stringify(validation.error)}</p>;
  return <StateProvider store={store}><VisibilityProvider><ActionProvider handlers={handlers(() => undefined, () => store.getSnapshot())}>
    <Renderer spec={spec} registry={registry} />
  </ActionProvider></VisibilityProvider></StateProvider>;
}
