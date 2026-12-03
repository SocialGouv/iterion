// @vitest-environment jsdom
import type { ReactElement } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { FallbackDecl } from "@/api/types";
import { BACKEND_UNSET_LABEL } from "@/lib/dslOptions";
import FallbacksFields from "./FallbacksFields";

afterEach(cleanup);

function wrap(ui: ReactElement) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(<QueryClientProvider client={client}>{ui}</QueryClientProvider>);
}

describe("FallbacksFields", () => {
  it("renders authored routes with a shortened model label", () => {
    wrap(
      <FallbacksFields
        value={[{ name: "terra", model: "openai-codex/gpt-5.6-terra" }]}
        onChange={vi.fn()}
      />,
    );
    expect(screen.getByText(/terra → gpt-5\.6-terra/)).toBeTruthy();
    expect(
      (screen.getByDisplayValue("openai-codex/gpt-5.6-terra") as HTMLInputElement).value,
    ).toBe("openai-codex/gpt-5.6-terra");
  });

  it("labels a route's empty backend as inheriting the node's, not as the host's call", () => {
    wrap(
      <FallbacksFields
        value={[{ name: "api", model: "openai/gpt-5.5" }]}
        onChange={vi.fn()}
      />,
    );
    expect(screen.getByRole("option", { name: "(inherits the node's backend)" })).toBeTruthy();
    expect(screen.queryByRole("option", { name: BACKEND_UNSET_LABEL })).toBeNull();
    expect(screen.getByRole("option", { name: "pi (deprecated)" })).toBeTruthy();
  });

  it("adds a named route through onChange", () => {
    const onChange = vi.fn();
    wrap(<FallbacksFields value={undefined} onChange={onChange} />);
    fireEvent.click(screen.getByText("Fallbacks"));
    fireEvent.click(screen.getByRole("button", { name: "Add route" }));
    expect(onChange).toHaveBeenCalledTimes(1);
    const next = onChange.mock.calls[0]![0] as FallbackDecl[];
    expect(next).toHaveLength(1);
    expect(next[0]!.name).toBe("api");
  });

  it("sanitizes the route name to a DSL ident", () => {
    const onChange = vi.fn();
    wrap(
      <FallbacksFields
        value={[{ name: "api", model: "openai/gpt-5.5" }]}
        onChange={onChange}
      />,
    );
    fireEvent.change(screen.getByDisplayValue("api"), {
      target: { value: "api-claw" },
    });
    const next = onChange.mock.calls[0]![0] as FallbackDecl[];
    expect(next[0]!.name).toBe("api_claw");

    onChange.mockClear();
    fireEvent.change(screen.getByDisplayValue("api"), {
      target: { value: "1route" },
    });
    const leading = onChange.mock.calls[0]![0] as FallbackDecl[];
    expect(leading[0]!.name).toBe("_1route");
  });

  it("restores a unique ident when Name is blanked", () => {
    const onChange = vi.fn();
    wrap(
      <FallbacksFields
        value={[{ name: "terra", model: "openai/gpt-5.5" }]}
        onChange={onChange}
      />,
    );
    fireEvent.change(screen.getByDisplayValue("terra"), {
      target: { value: "   " },
    });
    const next = onChange.mock.calls[0]![0] as FallbackDecl[];
    expect(next[0]!.name).toBe("api");
  });

  it("restores route_2 when api is already taken", () => {
    const onChange = vi.fn();
    wrap(
      <FallbacksFields
        value={[
          { name: "api", model: "openai/gpt-5.5" },
          { name: "terra", model: "openai/gpt-5.6-terra" },
        ]}
        onChange={onChange}
      />,
    );
    fireEvent.change(screen.getByDisplayValue("terra"), {
      target: { value: "" },
    });
    const next = onChange.mock.calls[0]![0] as FallbackDecl[];
    expect(next[1]!.name).toBe("route_2");
    expect(next[0]!.name).toBe("api");
  });
});
