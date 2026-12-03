import { useState } from "react";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Button } from "@/components/ui/Button";
import { useLocation } from "wouter";

import { confirmEmailChange, emailChangeMessage } from "@/api/auth";
import { useAuth } from "@/auth/AuthContext";
import { studioRoute } from "@/lib/scope";

// ConfirmEmail redeems the ?token=... of an email-change link. It never calls
// the API on load: mail scanners prefetch links, and a GET-triggered redeem
// would spend the one-shot token before its owner opens it. The POST runs on
// the explicit button only. The route is public and opens no session, so the
// page serves a signed-out browser and a signed-in one alike.
export default function ConfirmEmail() {
  const { user, reloadIdentity } = useAuth();
  const [, navigate] = useLocation();
  // Read once from the address: the token never changes for this page.
  const [token] = useState(() => new URL(window.location.href).searchParams.get("token") ?? "");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [confirmed, setConfirmed] = useState<string | null>(null);

  const confirm = async () => {
    if (!token) return;
    setErr(null);
    setBusy(true);
    try {
      const answer = await confirmEmailChange(token);
      setConfirmed(answer.email);
      // A signed-in browser holds the identity with the old address; the
      // re-read shows the new one everywhere. reloadIdentity never throws.
      if (user) await reloadIdentity();
    } catch (e) {
      setErr(emailChangeMessage(e));
    } finally {
      setBusy(false);
      // The token is spent or refused either way: it leaves the address bar
      // and the history entry, so no back/reload replays it.
      window.history.replaceState(window.history.state, "", window.location.pathname);
    }
  };

  return (
    <div className="min-h-screen flex items-center justify-center bg-surface-0 text-fg-default px-4">
      <div className="w-full max-w-md bg-surface-1 border border-border-subtle rounded-[var(--radius-lg)] p-8 shadow-[var(--shadow-lg)]">
        <h1 className="text-headline font-semibold mb-2">Confirm your new email</h1>
        {confirmed !== null ? (
          <div className="space-y-4">
            <InlineBanner tone="success" layout="inline">
              Your email is now {confirmed}.
            </InlineBanner>
            {user ? (
              <Button variant="primary" className="w-full" onClick={() => navigate(studioRoute("/account"), { replace: true })}>
                Back to account settings
              </Button>
            ) : (
              <Button variant="primary" className="w-full" onClick={() => navigate("/login", { replace: true })}>
                Sign in with your new email
              </Button>
            )}
          </div>
        ) : token === "" ? (
          <InlineBanner tone="danger" layout="inline">
            This confirmation link is incomplete. Open the link from the email again, or copy it
            whole into the address bar.
          </InlineBanner>
        ) : (
          <div className="space-y-3">
            <p className="text-sm text-fg-muted">
              Your account&apos;s email changes as soon as you confirm.
            </p>
            {err && (
              <InlineBanner tone="danger" layout="inline">
                {err}
              </InlineBanner>
            )}
            <Button
              variant="primary"
              className="w-full"
              loading={busy}
              onClick={() => void confirm()}
            >
              {busy ? "Working…" : "Confirm new address"}
            </Button>
          </div>
        )}
      </div>
    </div>
  );
}
