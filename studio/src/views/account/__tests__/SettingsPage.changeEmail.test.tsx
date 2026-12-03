// @vitest-environment jsdom
// The Profile tab's email change: a request mails a confirmation link to the
// new address and changes nothing yet, so success is a pending state. The
// refusals a user can act on (no password yet, no mailer on the server) get
// their own guidance instead of the transport sentence.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

vi.mock("@/api/auth", async () => {
  const actual = await vi.importActual<typeof import("@/api/auth")>("@/api/auth");
  return {
    ...actual,
    listSSOLinks: vi.fn(async () => ({ links: [] })),
    listProviders: vi.fn(async () => ({ signup_mode: "invite_only", providers: [] })),
    requestMyEmailChange: vi.fn(),
  };
});

vi.mock("@/auth/AuthContext", () => ({
  useAuth: () => ({
    user: { id: "u", email: "r@example.test", status: "active", is_super_admin: false },
    completeSignIn: vi.fn(async () => undefined),
    credentialSignedOut: vi.fn(),
    signOut: vi.fn(async () => undefined),
  }),
}));

vi.mock("@/views/account/ApiKeys", () => ({ default: () => null }));
vi.mock("@/views/account/OAuthConnections", () => ({ default: () => null }));
vi.mock("@/views/account/SharedQuota", () => ({ default: () => null }));
vi.mock("@/views/account/TokensPanel", () => ({ default: () => null }));
vi.mock("@/views/account/NotificationsPanel", () => ({ default: () => null }));

import SettingsPage from "@/views/account/SettingsPage";
import { ApiError, requestMyEmailChange } from "@/api/auth";
import { useServerInfoStore } from "@/store/serverInfo";
import type { ServerInfo } from "@/api/types";

function serverInfo(over: Partial<ServerInfo>) {
  useServerInfoStore.setState({
    info: { mode: "cloud", auth_required: true, email_enabled: true, ...over } as ServerInfo,
  });
}

beforeEach(() => {
  vi.clearAllMocks();
  serverInfo({});
});

afterEach(() => {
  cleanup();
});

function openProfileTab(): void {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <SettingsPage />
    </QueryClientProvider>,
  );
  // Radix selects a tab on mousedown (the click follows).
  fireEvent.mouseDown(screen.getByRole("tab", { name: "Profile" }));
  fireEvent.click(screen.getByRole("tab", { name: "Profile" }));
}

function submitEmailChange(newEmail: string, password: string): void {
  fireEvent.change(screen.getByLabelText("New email"), { target: { value: newEmail } });
  fireEvent.change(screen.getByLabelText("Current password to confirm the email change"), {
    target: { value: password },
  });
  fireEvent.click(screen.getByRole("button", { name: "Send confirmation link" }));
}

describe("the account's email change", () => {
  it("sends the typed address and password, then shows the pending link", async () => {
    const expires = new Date(Date.now() + 60 * 60_000).toISOString();
    vi.mocked(requestMyEmailChange).mockResolvedValueOnce({
      pending_email: "new@example.test",
      expires_at: expires,
    });
    openProfileTab();
    await screen.findByText("Change email");
    submitEmailChange("new@example.test", "current-pass");

    const banner = await screen.findByText(/Confirmation link sent to new@example\.test/);
    expect(banner.textContent).toContain("it expires in 60 minutes");
    expect(banner.textContent).toContain("Your address changes once you open it.");
    expect(requestMyEmailChange).toHaveBeenCalledWith("new@example.test", "current-pass");
  });

  it("sends an account without a password to set one through forgot password", async () => {
    vi.mocked(requestMyEmailChange).mockRejectedValueOnce(
      new ApiError("a password is required", 409, {
        error: "a password is required",
        error_code: "password_required",
      }),
    );
    openProfileTab();
    await screen.findByText("Change email");
    submitEmailChange("new@example.test", "whatever");

    const link = await screen.findByRole("link", { name: "Forgot password" });
    expect(link.getAttribute("href")).toBe("/auth/forgot-password");
  });

  it("says a taken address in its own words, not the server's", async () => {
    vi.mocked(requestMyEmailChange).mockRejectedValueOnce(
      new ApiError("identity: email already taken", 409, {
        error: "identity: email already taken",
        error_code: "email_taken",
      }),
    );
    openProfileTab();
    await screen.findByText("Change email");
    submitEmailChange("taken@example.test", "current-pass");

    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe("This address belongs to another account.");
    expect(screen.queryByText(/identity: email already taken/)).toBeNull();
  });

  it("says a server without a mailer cannot confirm, and offers no form", async () => {
    serverInfo({ email_enabled: false });
    openProfileTab();
    await screen.findByText("Change email");
    expect(screen.getByText(/This server sends no email/)).toBeTruthy();
    expect(screen.queryByLabelText("New email")).toBeNull();
    expect(screen.queryByRole("button", { name: "Send confirmation link" })).toBeNull();
  });

  it("is absent where the server has no auth stack", async () => {
    serverInfo({ auth_required: false });
    openProfileTab();
    await screen.findByRole("heading", { name: "Profile" });
    expect(screen.queryByText("Change email")).toBeNull();
  });
});
