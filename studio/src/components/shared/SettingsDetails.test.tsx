// @vitest-environment jsdom
import { useEffect, useState } from "react";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { SettingsDetails } from "./SettingsDetails";

afterEach(cleanup);

it("preserves a form draft across collapse and parent refresh without unmounting it", () => {
  const unmount = vi.fn();
  function Draft() {
    const [value, setValue] = useState("Initial");
    useEffect(() => unmount, []);
    return <input aria-label="Draft" value={value} onChange={e => setValue(e.target.value)} />;
  }
  const view = render(<SettingsDetails title="Metadata"><Draft /></SettingsDetails>);
  const summary = screen.getByText("Metadata");
  const details = summary.closest("details")!;
  expect(details.open).toBe(false);
  fireEvent.click(summary);
  const input = screen.getByRole("textbox", { name: "Draft" }) as HTMLInputElement;
  fireEvent.change(input, { target: { value: "Unsaved draft" } });
  fireEvent.click(summary);
  expect(details.open).toBe(false);
  view.rerender(<SettingsDetails title="Metadata" description="Refreshed"><Draft /></SettingsDetails>);
  expect(unmount).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("Metadata"));
  expect(screen.getByRole("textbox", { name: "Draft" })).toBe(input);
  expect(input.value).toBe("Unsaved draft");
});
