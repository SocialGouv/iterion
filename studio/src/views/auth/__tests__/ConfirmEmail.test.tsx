// @vitest-environment jsdom
// The email-change link is one-shot and mail scanners prefetch links: the
// page must not redeem on load, only on the user's explicit confirmation.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";

vi.mock("@/api/auth", async () => {
  const actual = await vi.importActual<typeof import("@/api/auth")>("@/api/auth");
  return { ...actual, confirmEmailChange: vi.fn() };
});

const reloadIdentity = vi.fn(async () => undefined);
let signedIn: boolean;

vi.mock("@/auth/AuthContext", () => ({
  useAuth: () => ({
    user: signedIn ? { id: "u", email: "old@example.test", status: "active", is_super_admin: false } : null,
    reloadIdentity,
  }),
}));

const navigate = vi.fn();
vi.mock("wouter", () => ({
  useLocation: () => ["/auth/email/confirm", navigate],
}));

import ConfirmEmail from "@/views/auth/ConfirmEmail";
import { ApiError, confirmEmailChange } from "@/api/auth";

beforeEach(() => {
  vi.clearAllMocks();
  signedIn = false;
  window.history.replaceState({}, "", "/auth/email/confirm?token=iae_change-token");
});

afterEach(() => {
  cleanup();
});

async function renderAndSettle(): Promise<void> {
  render(<ConfirmEmail />);
  await screen.findByRole("button", { name: "Confirm new address" });
  // Let every effect and microtask of the load run before judging it.
  await act(async () => {
    await new Promise((r) => setTimeout(r, 20));
  });
}

describe("ConfirmEmail", () => {
  it("redeems nothing on load, then confirms on the click and re-reads a signed-in identity", async () => {
    signedIn = true;
    vi.mocked(confirmEmailChange).mockResolvedValueOnce({ email: "new@example.test" });
    await renderAndSettle();
    expect(confirmEmailChange).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Confirm new address" }));
    expect(await screen.findByText("Your email is now new@example.test.")).toBeTruthy();
    expect(confirmEmailChange).toHaveBeenCalledWith("iae_change-token");
    await waitFor(() => expect(reloadIdentity).toHaveBeenCalledTimes(1));
    fireEvent.click(screen.getByRole("button", { name: "Back to account settings" }));
    // The page leaves no history entry holding its spent link behind.
    expect(navigate).toHaveBeenCalledWith("~/studio/account", { replace: true });
  });

  it("offers a signed-out browser to sign in, and re-reads no identity", async () => {
    vi.mocked(confirmEmailChange).mockResolvedValueOnce({ email: "new@example.test" });
    await renderAndSettle();
    fireEvent.click(screen.getByRole("button", { name: "Confirm new address" }));
    await screen.findByText("Your email is now new@example.test.");
    fireEvent.click(screen.getByRole("button", { name: "Sign in with your new email" }));
    expect(navigate).toHaveBeenCalledWith("/login", { replace: true });
    expect(reloadIdentity).not.toHaveBeenCalled();
  });

  it("shows a dead link's refusal in the page's words, once, not the server's", async () => {
    const raw =
      "auth: this email change link is invalid, used or expired — request a new one from your account settings";
    vi.mocked(confirmEmailChange).mockRejectedValueOnce(
      new ApiError(raw, 400, { error: raw, error_code: "email_change_link_invalid" }),
    );
    await renderAndSettle();
    fireEvent.click(screen.getByRole("button", { name: "Confirm new address" }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(
      "This link is invalid, already used or expired. Request a new link from your account settings.",
    );
    expect(alert.textContent).not.toContain("auth:");
    expect(screen.queryByText(/Your email is now/)).toBeNull();
  });

  for (const outcome of ["confirmed", "refused"] as const) {
    it(`drops the token from the address once the link is ${outcome}`, async () => {
      if (outcome === "confirmed") {
        vi.mocked(confirmEmailChange).mockResolvedValueOnce({ email: "new@example.test" });
      } else {
        vi.mocked(confirmEmailChange).mockRejectedValueOnce(
          new ApiError("identity: email already taken", 409, {
            error: "identity: email already taken",
            error_code: "email_taken",
          }),
        );
      }
      await renderAndSettle();
      expect(window.location.search).toContain("token=");
      fireEvent.click(screen.getByRole("button", { name: "Confirm new address" }));
      await waitFor(() => expect(confirmEmailChange).toHaveBeenCalledTimes(1));
      await waitFor(() => expect(window.location.href).not.toContain("token="));
      expect(window.location.pathname).toBe("/auth/email/confirm");
    });
  }

  it("explains an incomplete link instead of offering a confirmation", async () => {
    window.history.replaceState({}, "", "/auth/email/confirm");
    render(<ConfirmEmail />);
    expect(await screen.findByText(/This confirmation link is incomplete/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Confirm new address" })).toBeNull();
    expect(confirmEmailChange).not.toHaveBeenCalled();
  });
});
