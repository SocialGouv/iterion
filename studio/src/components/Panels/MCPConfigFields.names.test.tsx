// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { DocumentStoreProvider, createDocumentStore } from "@/store/document";
import MCPConfigFields from "./forms/MCPConfigFields";

// An mcp block's servers and disable lists are written bare (`servers:
// [github]`) and read back as names only: a server name the .bot syntax
// cannot read is refused in the field, not by the save.

afterEach(cleanup);

function mount() {
  const store = createDocumentStore();
  const onChange = vi.fn();
  render(
    <DocumentStoreProvider store={store}>
      <MCPConfigFields scope="node" value={undefined} onChange={onChange} />
    </DocumentStoreProvider>,
  );
  return onChange;
}

describe("MCPConfigFields", () => {
  for (const label of ["Servers (allow)", "Servers (disable)"]) {
    it(`refuses a name the .bot syntax does not read in ${label}`, () => {
      const onChange = mount();
      const input = screen.getByLabelText(label);
      fireEvent.change(input, { target: { value: "github-mcp" } });
      fireEvent.keyDown(input, { key: "Enter" });
      expect(onChange).not.toHaveBeenCalled();
      expect(screen.getByRole("alert").textContent).toContain("github_mcp");
    });
  }
});
