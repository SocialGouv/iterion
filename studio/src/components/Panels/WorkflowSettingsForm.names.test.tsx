// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import type { IterDocument } from "@/api/types";
import { DocumentStoreProvider, createDocumentStore } from "@/store/document";
import WorkflowSettingsForm from "./WorkflowSettingsForm";

// A resource's name is written bare (`resources:\n    gpu: 2`) and read
// back as a name only: a name the .bot syntax cannot read is refused in the
// field and never reaches the document.

afterEach(cleanup);

function mount() {
  const store = createDocumentStore();
  store.getState().setDocument({
    prompts: [],
    schemas: [],
    agents: [],
    judges: [],
    routers: [],
    humans: [],
    tools: [],
    computes: [],
    workflows: [{ name: "main", entry: "start", edges: [], resources: { gpu: 2 } }],
    comments: [],
  } as IterDocument);
  render(
    <DocumentStoreProvider store={store}>
      <WorkflowSettingsForm />
    </DocumentStoreProvider>,
  );
  return () => store.getState().document!.workflows[0]!.resources;
}

function resourceName(): HTMLInputElement {
  const input = screen.getAllByDisplayValue("gpu")[0];
  if (!input) throw new Error("no resource name field");
  return input as HTMLInputElement;
}

describe("WorkflowSettingsForm resources", () => {
  it("refuses a resource name the .bot syntax does not read, and says why", () => {
    const resources = mount();
    const input = resourceName();
    fireEvent.focus(input);
    fireEvent.change(input, { target: { value: "gpu-a100" } });
    fireEvent.blur(input);
    expect(resources()).toEqual({ gpu: 2 });
    expect(screen.getByRole("alert").textContent).toContain("gpu_a100");
  });

  it("renames a resource to a name the syntax reads", () => {
    const resources = mount();
    const input = resourceName();
    fireEvent.focus(input);
    fireEvent.change(input, { target: { value: "gpu_a100" } });
    fireEvent.blur(input);
    expect(resources()).toEqual({ gpu_a100: 2 });
  });
});
