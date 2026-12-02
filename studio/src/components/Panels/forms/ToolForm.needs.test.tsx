// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import type { IterDocument } from "@/api/types";
import { DocumentStoreProvider, createDocumentStore, useDocumentStore } from "@/store/document";
import ToolForm from "./ToolForm";

// A node's needs are resource names written bare (`needs: [gpu]`) and read
// back as names only: a name the .bot syntax cannot read is refused in the
// field and never reaches the document.

afterEach(cleanup);

function Inspector() {
  const decl = useDocumentStore((s) => s.document?.tools[0]);
  return decl ? <ToolForm decl={decl} /> : null;
}

function mount() {
  const store = createDocumentStore();
  store.getState().setDocument({
    prompts: [],
    schemas: [],
    agents: [],
    judges: [],
    routers: [],
    humans: [],
    tools: [{ name: "lint", command: "make lint" }],
    computes: [],
    workflows: [],
    comments: [],
  } as unknown as IterDocument);
  render(
    <DocumentStoreProvider store={store}>
      <Inspector />
    </DocumentStoreProvider>,
  );
  return () => store.getState().document!.tools[0]!;
}

describe("ToolForm needs", () => {
  it("refuses a resource name the .bot syntax does not read", () => {
    const current = mount();
    const input = screen.getByLabelText("Needs (resources)");
    fireEvent.change(input, { target: { value: "gpu-a100" } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(current().needs).toBeUndefined();
    expect(screen.getByRole("alert").textContent).toContain("gpu_a100");

    fireEvent.change(input, { target: { value: "gpu_a100" } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(current().needs).toEqual(["gpu_a100"]);
  });
});
