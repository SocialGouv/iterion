import { useState } from "react";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Button } from "@/components/ui/Button";
import { Input } from "@/components/ui/Input";
import {
  PASSWORD_REQUIRED_CODE,
  emailChangeMessage,
  errorCodeOf,
  requestMyEmailChange,
  type EmailChangePending,
} from "@/api/auth";

// minutesUntil is the whole number of minutes left before an RFC 3339
// instant, null when the instant does not parse.
function minutesUntil(iso: string): number | null {
  const at = Date.parse(iso);
  if (Number.isNaN(at)) return null;
  return Math.max(1, Math.round((at - Date.now()) / 60_000));
}

// ChangeEmailSection requests a move of the signed-in account's address. The
// server mails a confirmation link to the NEW address and changes nothing
// until it is opened, so success here is a pending state, not a new email.
// emailEnabled false means the server has no mailer: no link can be sent and
// the form would only be refused, so the card explains instead.
export default function ChangeEmailSection({
  currentEmail,
  emailEnabled,
}: {
  currentEmail?: string;
  emailEnabled: boolean;
}) {
  const [newEmail, setNewEmail] = useState("");
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<{ code: string; message: string } | null>(null);
  const [pending, setPending] = useState<EmailChangePending | null>(null);

  const submit = async (ev: React.FormEvent) => {
    ev.preventDefault();
    setErr(null);
    setPending(null);
    const target = newEmail.trim();
    if (currentEmail && target.toLowerCase() === currentEmail.toLowerCase()) {
      setErr({ code: "", message: "This is already your email address." });
      return;
    }
    setBusy(true);
    try {
      const answer = await requestMyEmailChange(target, password);
      setPending(answer);
      setNewEmail("");
      setPassword("");
    } catch (e) {
      setErr({
        code: errorCodeOf(e),
        message: emailChangeMessage(e),
      });
    } finally {
      setBusy(false);
    }
  };

  const minutes = pending ? minutesUntil(pending.expires_at) : null;

  return (
    <section className="space-y-3 text-sm bg-surface-1 border border-border-subtle rounded p-4">
      <div>
        <h3 className="font-medium">Change email</h3>
        <p className="text-xs text-fg-subtle mt-0.5">
          A confirmation link is sent to the new address. Your email changes only once you
          open it.
        </p>
      </div>
      {!emailEnabled ? (
        <p className="text-xs text-fg-muted">
          This server sends no email, so it cannot confirm a new address. Ask a platform
          administrator to change your email.
        </p>
      ) : (
        <form onSubmit={submit} className="space-y-2 max-w-md">
          <div>
            <label htmlFor="settings-new-email" className="sr-only">
              New email
            </label>
            <Input
              size="md"
              type="email"
              id="settings-new-email"
              placeholder="New email"
              value={newEmail}
              onChange={(e) => setNewEmail(e.target.value)}
              autoComplete="email"
              required
            />
          </div>
          <div>
            <label htmlFor="settings-email-current-password" className="sr-only">
              Current password to confirm the email change
            </label>
            <Input
              size="md"
              type="password"
              id="settings-email-current-password"
              placeholder="Current password (to confirm)"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              autoComplete="current-password"
              required
            />
          </div>
          {err && (
            <InlineBanner tone="danger" layout="inline">
              {err.code === PASSWORD_REQUIRED_CODE ? (
                <>
                  Your account has no password yet, and an email change is confirmed with
                  it. Set one first through{" "}
                  <a href="/auth/forgot-password" className="underline">
                    Forgot password
                  </a>
                  , then come back here.
                </>
              ) : (
                err.message
              )}
            </InlineBanner>
          )}
          {pending && (
            <InlineBanner tone="success" layout="inline">
              Confirmation link sent to {pending.pending_email}
              {minutes !== null ? ` — it expires in ${minutes} minutes` : ""}. Your address
              changes once you open it.
            </InlineBanner>
          )}
          <Button variant="primary" type="submit" loading={busy}>
            {busy ? "Working…" : "Send confirmation link"}
          </Button>
        </form>
      )}
    </section>
  );
}
