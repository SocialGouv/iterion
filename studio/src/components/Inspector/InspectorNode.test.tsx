// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { createDocumentStore, DocumentStoreProvider } from "@/store/document";
import InspectorNode from "./InspectorNode";

// The node forms share an import path whose vendor barrels vitest cannot
// resolve (@lobehub/ui → @base-ui/react/merge-props, same trap as
// AgentForm.permission.test). They are not the subject here — the rename
// field is.
vi.mock("@/components/Panels/forms/AgentForm", () => ({ default: () => null }));
vi.mock("@/components/Panels/forms/RouterForm", () => ({ default: () => null }));
vi.mock("@/components/Panels/forms/HumanForm", () => ({ default: () => null }));
vi.mock("@/components/Panels/forms/ToolForm", () => ({ default: () => null }));
vi.mock("@/components/Panels/forms/ComputeForm", () => ({ default: () => null }));

afterEach(cleanup);

function renderTools(names: [string, ...string[]]) {
  return renderToolsWith(names).store;
}

function renderToolsWith(names: [string, ...string[]]) {
  const store = createDocumentStore();
  store.getState().setDocument({
    prompts: [],
    schemas: [],
    agents: [],
    judges: [],
    routers: [],
    humans: [],
    tools: names.map((name) => ({ name, command: "echo hi" })),
    computes: [],
    workflows: [],
    comments: [],
  } as never);
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const tree = (nodeId: string) => (
    <QueryClientProvider client={client}>
      <DocumentStoreProvider store={store}>
        <InspectorNode nodeId={nodeId} />
      </DocumentStoreProvider>
    </QueryClientProvider>
  );
  const { rerender } = render(tree(names[0]));
  return { store, select: (nodeId: string) => rerender(tree(nodeId)) };
}

function renameTo(name: string) {
  fireEvent.click(screen.getByTitle("Click to rename"));
  const field = screen.getByRole("textbox", { name: "Rename node" });
  fireEvent.change(field, { target: { value: name } });
  fireEvent.keyDown(field, { key: "Enter" });
}

describe("InspectorNode", () => {
  it("names its inline rename field (RGAA 11.1)", () => {
    renderTools(["scanner"]);
    fireEvent.click(screen.getByTitle("Click to rename"));
    expect(screen.getByRole("textbox", { name: "Rename node" })).toBeTruthy();
  });

  // The header's rename is an editor that names a node like the forms'
  // Name field: a name the .bot syntax cannot read back, or another node's,
  // is refused there and never reaches the document.
  it("refuses a name the .bot syntax does not read, and says why", () => {
    const store = renderTools(["scanner"]);
    renameTo("code-review");
    expect(store.getState().document?.tools.map((t) => t.name)).toEqual(["scanner"]);
    expect(screen.getByRole("alert").textContent).toContain("code_review");
    expect(screen.getByRole("textbox", { name: "Rename node" }).getAttribute("aria-invalid")).toBe("true");
  });

  it("refuses a reserved target as a node's name", () => {
    const store = renderTools(["scanner"]);
    renameTo("done");
    expect(store.getState().document?.tools.map((t) => t.name)).toEqual(["scanner"]);
    expect(screen.getByRole("alert").textContent).toContain("reserved target");
  });

  it("refuses another node's name", () => {
    const store = renderTools(["scanner", "linter"]);
    renameTo("linter");
    expect(store.getState().document?.tools.map((t) => t.name)).toEqual(["scanner", "linter"]);
    expect(screen.getByRole("alert").textContent).toContain("already exists");
  });

  // A refused name keeps the field open; selecting another node must drop
  // that edit, or fixing the draft there renames the other node.
  it("drops a refused edit when the selection moves to another node", () => {
    const { store, select } = renderToolsWith(["scanner", "linter"]);
    fireEvent.click(screen.getByTitle("Click to rename"));
    const field = screen.getByRole("textbox", { name: "Rename node" });
    fireEvent.change(field, { target: { value: "code-review" } });
    fireEvent.blur(field);
    select("linter");
    expect(screen.queryByRole("textbox", { name: "Rename node" })).toBeNull();
    renameTo("code_review");
    expect(store.getState().document?.tools.map((t) => t.name)).toEqual(["scanner", "code_review"]);
  });

  it("commits a name the syntax reads", () => {
    const store = renderTools(["scanner"]);
    renameTo("code_review");
    expect(store.getState().document?.tools.map((t) => t.name)).toEqual(["code_review"]);
  });
});
