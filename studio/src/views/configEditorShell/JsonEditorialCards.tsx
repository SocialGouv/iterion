import { createContext, useContext } from "react";
import { defineCatalog, type Spec } from "@json-render/core";
import { ActionProvider, defineRegistry, Renderer, StateProvider, VisibilityProvider } from "@json-render/react";
import { schema } from "@json-render/react/schema";
import { z } from "zod";
import { EditorialComparison, EditorialPreview, type EditorialCardsProps } from "./EditorialCards";

// A stable host composition over typed results, not model-generated executable
// UI. State and commands stay with the native thread; lazy failure is harmless.
const Context = createContext<EditorialCardsProps | null>(null);
const catalog = defineCatalog(schema, { components: {
  Stack: { props: z.object({}), slots: ["default"] },
  Comparison: { props: z.object({}) },
  Preview: { props: z.object({}) },
}, actions: {} });
function Bound({ preview = false }: { preview?: boolean }) {
  const props = useContext(Context);
  return props ? preview ? <EditorialPreview {...props} /> : <EditorialComparison {...props} /> : null;
}
const { registry } = defineRegistry(catalog, { components: {
  Stack: ({ children }) => <div className="flex flex-col gap-3">{children}</div>,
  Comparison: () => <Bound />,
  Preview: () => <Bound preview />,
} });
const spec: Spec = { root: "root", elements: {
  root: { type: "Stack", props: {}, children: ["comparison", "preview"] },
  comparison: { type: "Comparison", props: {} }, preview: { type: "Preview", props: {} },
} };
export default function JsonEditorialCards(props: EditorialCardsProps) {
  return <Context.Provider value={props}><StateProvider><VisibilityProvider><ActionProvider handlers={{}}>
    <Renderer spec={spec} registry={registry} />
  </ActionProvider></VisibilityProvider></StateProvider></Context.Provider>;
}
