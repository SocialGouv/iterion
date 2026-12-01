import { useState } from "react";
import { Link } from "wouter";

import type { BotSetup } from "@/api/botSetup";
import { Badge, Button, InlineBanner } from "@/components/ui";
import CredentialPreview from "@/views/account/CredentialPreview";

const TIER_NAMES: Record<string, string> = {
  user: "personal",
  team: "team",
  org: "organization",
  pool: "shared pool",
  platform: "platform",
};

const PROVIDER_NAMES: Record<string, string> = {
  anthropic: "Anthropic",
  openai: "OpenAI",
  zai: "Z.ai",
  claude_code: "Claude Code",
  codex: "Codex",
};

/** A credential kind the launch asks for ("api_key:anthropic",
 *  "oauth:claude_code"), in words; an unknown spelling reads as sent. */
export function wantLabel(want: string): string {
  const [source, ref = ""] = want.split(":", 2);
  const name = PROVIDER_NAMES[ref] ?? ref;
  if (source === "api_key") return `${name} API key`;
  if (source === "oauth") return `${name} subscription`;
  return want;
}

/** Funding: which account a launch of this bot by the viewer would spend,
 *  and where to add one when none is found. */
export default function FundingStep({ setup, teamID }: { setup: BotSetup; teamID: string }) {
  const f = setup.funding;
  const [full, setFull] = useState(false);
  const wants = f.wants ?? [];
  // No credential: a refused launch (missing), or none found while the
  // runner's environment may still fund the run (attention).
  const noCredential = f.state !== "n/a" && f.state !== "unknown" && !f.credential_label;
  return (
    <>
      {noCredential ? (
        <InlineBanner
          tone={f.state === "missing" ? "danger" : "warning"}
          layout="inline"
          title={f.state === "missing" ? "A run would be refused" : "No credential found"}
        >
          <p>{f.reason || "No credential matches the models this bot uses."}</p>
          {wants.length > 0 && (
            <p className="mt-1">
              This bot asks for {wants.map(wantLabel).join(", or ")}.
            </p>
          )}
        </InlineBanner>
      ) : (
        f.credential_label && (
          <p className="flex flex-wrap items-center gap-2 text-xs text-fg-muted">
            <span>Your launch would spend</span>
            <span className="font-medium text-fg-default">{f.provider}</span>
            <span className="font-mono text-fg-default">“{f.credential_label}”</span>
            {f.credential_tier && (
              <Badge variant="neutral" size="sm">
                {TIER_NAMES[f.credential_tier] ?? f.credential_tier}
              </Badge>
            )}
          </p>
        )
      )}
      {!noCredential && f.warnings.length > 0 && (
        // Notes on a funded launch read as information: several are the
        // preview's standing disclaimers, not a problem with this bot.
        <InlineBanner tone={f.state === "ok" ? "info" : "warning"} layout="inline">
          <ul className="list-disc pl-4">
            {f.warnings.map((w) => (
              <li key={w}>{w}</li>
            ))}
          </ul>
        </InlineBanner>
      )}
      {f.daily_cap_reached && (
        <InlineBanner tone="warning" layout="inline">
          The team&apos;s daily spending cap is reached: new runs wait until it resets.
        </InlineBanner>
      )}
      <div className="flex flex-wrap gap-2">
        {noCredential && (
          <>
            <Link href={`/teams/${encodeURIComponent(teamID)}?tab=api-keys`}>
              <Button variant="primary" size="sm">
                Add an API key
              </Button>
            </Link>
            <Link href="/integrations?tab=providers">
              <Button variant="secondary" size="sm">
                Connect a subscription
              </Button>
            </Link>
          </>
        )}
        {f.state !== "n/a" && (
          <Button variant="ghost" size="sm" aria-expanded={full} onClick={() => setFull((v) => !v)}>
            {full ? "Hide the full preview" : "Full preview…"}
          </Button>
        )}
      </div>
      {full && <CredentialPreview teamID={teamID} />}
    </>
  );
}
