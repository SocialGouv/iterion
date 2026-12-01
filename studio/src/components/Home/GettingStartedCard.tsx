import { CheckIcon } from "@radix-ui/react-icons";
import { Link } from "wouter";

import type { ForgeTeamRepo } from "@/api/forgeConnections";
import type { BotSetupSummary } from "@/api/botSetup";
import type { RunSummary } from "@/api/runs";

// GettingStartedCard is the cloud golden path, rendered on Home while any
// step is incomplete. It starts from the bot, the unit the studio connects:
// pick or upload a bot → finish its setup on its page (repositories,
// triggers, secrets, funding) → a first run. Each step checks off from live
// state, so the card doubles as onboarding progress and disappears once the
// operator is productive (no permanent chrome).
export default function GettingStartedCard({
  repos,
  runs,
  summary,
}: {
  repos: ForgeTeamRepo[];
  runs: RunSummary[];
  /** The team's bot setup summary; null while unknown (absent or failed). */
  summary: BotSetupSummary | null;
}) {
  // The bots the team wired something for. Without a summary, the repos'
  // bots are the evidence the studio holds.
  const configured = summary
    ? Object.entries(summary.bots)
        .filter(([, b]) => b.configured)
        .map(([name, b]) => ({ name, ready: b.overall === "ok" || b.overall === "n/a" }))
    : [...new Set(repos.flatMap((r) => r.bot_ids ?? []))].map((name) => ({
        name,
        ready: true,
      }));
  const hasBot = configured.length > 0;
  const setUp = configured.some((b) => b.ready);
  const hasRun = runs.length > 0;
  if (hasBot && setUp && hasRun) return null;

  // The bot to finish: the first one still needing the operator, else any.
  const focus = configured.find((b) => !b.ready) ?? configured[0];
  const botHref = focus ? `/bots/${encodeURIComponent(focus.name)}` : "/bots";

  const steps: Array<{
    label: string;
    detail: string;
    href: string;
    done: boolean;
  }> = [
    {
      label: "Pick or upload a bot",
      detail: "Choose one from the catalog, or upload your own.",
      href: "/bots",
      done: hasBot,
    },
    {
      label: "Finish its setup",
      detail: "Its page lists what is left: repositories, triggers, secrets, funding.",
      href: focus ? `${botHref}#setup` : "/bots",
      done: setUp,
    },
    {
      label: "First run",
      detail: "Test it, or let its first event start it.",
      href: botHref,
      done: hasRun,
    },
  ];
  const next = steps.find((s) => !s.done);

  return (
    <section className="rounded-[var(--radius-lg)] border border-border-default bg-surface-1 p-4 shadow-[var(--shadow-sm)]">
      <h2 className="text-xs font-semibold uppercase tracking-wider text-fg-muted">
        Get started
      </h2>
      <ol className="mt-3 space-y-2">
        {steps.map((s, i) => {
          const isNext = next === s;
          return (
            <li key={s.label} className="flex items-start gap-2.5">
              <span
                aria-hidden
                className={`mt-0.5 flex h-5 w-5 shrink-0 items-center justify-center rounded-full border text-micro font-semibold ${
                  s.done
                    ? "border-success/40 bg-success-soft text-success-fg"
                    : isNext
                      ? "border-accent bg-accent text-accent-fg"
                      : "border-border-default bg-surface-2 text-fg-subtle"
                }`}
              >
                {s.done ? <CheckIcon className="h-3 w-3" /> : i + 1}
              </span>
              <div className="min-w-0 flex-1">
                {s.done ? (
                  <span className="text-label text-fg-muted line-through decoration-fg-subtle/60">
                    {s.label}
                  </span>
                ) : (
                  <Link
                    href={s.href}
                    className={`text-label hover:underline ${
                      isNext ? "font-medium text-accent-text" : "text-fg-default"
                    }`}
                  >
                    {s.label} →
                  </Link>
                )}
                {!s.done && (
                  <p className="text-caption text-fg-subtle">{s.detail}</p>
                )}
              </div>
            </li>
          );
        })}
      </ol>
    </section>
  );
}
