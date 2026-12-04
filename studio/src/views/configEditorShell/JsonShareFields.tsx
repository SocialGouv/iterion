import { createContext, useContext, useMemo } from "react";
import { defineCatalog, type Spec } from "@json-render/core";
import { ActionProvider, defineRegistry, Renderer, StateProvider, VisibilityProvider } from "@json-render/react";
import { schema } from "@json-render/react/schema";
import { z } from "zod";

import { StringField, ArrayField } from "./ShareFields";
import type { Draft, EditableField, FieldValue } from "./fieldModel";

interface Props {
  fields: EditableField[];
  draft: Draft;
  disabled: boolean;
  onChange: (path: string, value: FieldValue) => void;
}

// Composition only. The existing editor owns the draft and commands; neither
// credentials nor SHA nor an independent state store enter this renderer.
const FieldsContext = createContext<Props | null>(null);
const catalog = defineCatalog(schema, {
  components: {
    Stack: { props: z.object({}), slots: ["default"] },
    StringField: { props: z.object({ path: z.string() }) },
    ArrayField: { props: z.object({ path: z.string() }) },
  },
  actions: {},
});

function BoundField({ path, kind }: { path: string; kind: EditableField["kind"] }) {
  const editor = useContext(FieldsContext);
  const field = editor?.fields.find((candidate) => candidate.path === path && candidate.kind === kind);
  if (!editor || !field) return null;
  const onChange = (value: FieldValue) => editor.onChange(field.path, value);
  return kind === "string" ? (
    <StringField field={field} value={editor.draft[path] as string} disabled={editor.disabled} onChange={onChange} />
  ) : (
    <ArrayField field={field} value={editor.draft[path] as string[]} disabled={editor.disabled} onChange={onChange} />
  );
}

const { registry } = defineRegistry(catalog, {
  components: {
    Stack: ({ children }) => <div className="flex flex-col gap-3">{children}</div>,
    StringField: ({ props }) => <BoundField path={props.path} kind="string" />,
    ArrayField: ({ props }) => <BoundField path={props.path} kind="array" />,
  },
});

// Built exclusively from the server's editable projection, never from URL or
// user-provided JSON. Loading bot-owned arbitrary specs is a separate contract.
function composition(fields: EditableField[]): Spec {
  const elements: Spec["elements"] = {};
  const children = fields.map((field, index) => {
    const id = `field-${index}`;
    elements[id] = { type: field.kind === "string" ? "StringField" : "ArrayField", props: { path: field.path } };
    return id;
  });
  elements.root = { type: "Stack", props: {}, children };
  return { root: "root", elements };
}

export default function JsonShareFields(props: Props) {
  const spec = useMemo(() => composition(props.fields), [props.fields]);
  return (
    <FieldsContext.Provider value={props}>
      <StateProvider><VisibilityProvider><ActionProvider handlers={{}}>
        <Renderer spec={spec} registry={registry} />
      </ActionProvider></VisibilityProvider></StateProvider>
    </FieldsContext.Provider>
  );
}
