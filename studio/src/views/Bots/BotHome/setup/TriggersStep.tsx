import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Link } from "wouter";

import {
  type BotSetup,
  type SetupInvocationKind,
  type SetupSchedule,
  type SetupWebhook,
  invalidateBotSetup,
} from "@/api/botSetup";
import { updateTeamSchedule } from "@/api/schedules";
import { Badge, Button, InlineBanner, Input } from "@/components/ui";
import { errorMessage } from "@/lib/errorHints";
import { formatDateTime } from "@/lib/format";
import { humanizeCron } from "@/lib/humanizeCron";
import { useUIStore } from "@/store/ui";
import { DeliveriesDrawer } from "@/views/teams/tabs/webhooks/DeliveriesDrawer";

const KIND_LABELS: Record<SetupInvocationKind, string> = {
  forge: "forge event",
  command: "slash command",
  schedule: "schedule",
  board: "board event",
  keepalive: "keepalive",
  connector: "connector event",
};

/** A declared kind's label; a kind this studio does not know reads as sent. */
function kindLabel(k: string): string {
  return (KIND_LABELS as Record<string, string | undefined>)[k] ?? k;
}

/** Triggers: what the manifest declares against what is wired, and the
 *  way to wire each kind that is not. */
export default function TriggersStep({
  setup,
  teamID,
  botName,
  addHref,
}: {
  setup: BotSetup;
  teamID: string;
  botName: string;
  addHref: string;
}) {
  const t = setup.triggers;
  const [deliveriesFor, setDeliveriesFor] = useState<SetupWebhook | null>(null);
  const subsByKind = (k: string) => t.subscriptions.filter((s) => s.kind === k);
  // Only enabled wiring wires a kind: a disabled subscription or schedule is
  // listed, not counted.
  const wiredKinds = new Set<string>(t.subscriptions.filter((s) => s.enabled).map((s) => s.kind));
  if (t.schedules.some((s) => s.enabled)) wiredKinds.add("schedule");
  if (setup.repositories.repos.length > 0) {
    wiredKinds.add("forge");
    wiredKinds.add("command");
  }
  const unwired = t.declared.filter((k) => !wiredKinds.has(k));

  return (
    <>
      {t.declared.length > 0 && (
        <p className="flex flex-wrap items-center gap-1 text-xs text-fg-muted">
          Declared:
          {t.declared.map((k) => (
            <Badge key={k} variant="info" size="sm">
              {kindLabel(k)}
            </Badge>
          ))}
        </p>
      )}

      {t.schedules.length > 0 && (
        <ul className="space-y-1.5">
          {t.schedules.map((s) => (
            <ScheduleRow key={s.id} teamID={teamID} botName={botName} schedule={s} />
          ))}
        </ul>
      )}

      {t.webhooks.length > 0 && (
        <ul className="space-y-1">
          {t.webhooks.map((w) => (
            <li key={w.id} className="flex flex-wrap items-center gap-2 text-xs">
              <Badge variant="neutral" size="sm">
                webhook
              </Badge>
              <span className="text-fg-default">{w.name}</span>
              {w.repo_full_name && <span className="font-mono text-fg-muted">{w.repo_full_name}</span>}
              <Badge variant={w.enabled ? "success" : "warning"} size="sm">
                {w.enabled ? "active" : "disabled"}
              </Badge>
              <span className="text-fg-muted">
                {w.last_delivery_at ? `last delivery ${formatDateTime(w.last_delivery_at)}` : "no delivery yet"}
              </span>
              <Button
                variant="ghost"
                size="sm"
                aria-label={`Deliveries of ${w.name}`}
                onClick={() => setDeliveriesFor(w)}
              >
                Deliveries
              </Button>
            </li>
          ))}
        </ul>
      )}

      {t.subscriptions.length > 0 && (
        <p className="text-xs text-fg-muted">
          {(["board", "keepalive", "connector"] as const)
            .map((k) => ({ k, n: subsByKind(k).length }))
            .filter((x) => x.n > 0)
            .map((x) => `${x.n} ${KIND_LABELS[x.k]} subscription${x.n === 1 ? "" : "s"}`)
            .join(" · ") || `${t.subscriptions.length} subscription(s)`}{" "}
          —{" "}
          <Link href="/triggers" className="text-accent-text underline">
            manage in Automations
          </Link>
        </p>
      )}

      {unwired.length > 0 && (
        <ul className="space-y-1.5">
          {unwired.map((k) => (
            <li key={k} className="flex flex-wrap items-center gap-2 text-xs">
              <Badge variant="warning" size="sm">
                not active
              </Badge>
              <span className="text-fg-default">{kindLabel(k)}</span>
              <UnwiredAction kind={k} botName={botName} addHref={addHref} />
            </li>
          ))}
        </ul>
      )}

      {t.declared.length === 0 &&
        t.schedules.length === 0 &&
        t.webhooks.length === 0 &&
        t.subscriptions.length === 0 && (
          <p className="text-xs text-fg-muted">
            This bot declares no trigger — it runs when launched.{" "}
            <Link href="/triggers" className="text-accent-text underline">
              Add one in Automations
            </Link>
          </p>
        )}

      {deliveriesFor && (
        <DeliveriesDrawer
          teamID={teamID}
          webhook={deliveriesFor}
          onClose={() => setDeliveriesFor(null)}
        />
      )}
    </>
  );
}

function UnwiredAction({
  kind,
  botName,
  addHref,
}: {
  kind: string;
  botName: string;
  addHref: string;
}) {
  switch (kind) {
    case "forge":
    case "command":
    case "schedule":
      // Forge events, commands and repo schedules are provisioned by adding
      // the bot to a repository.
      return (
        <Link href={addHref} className="text-accent-text underline">
          Add to repo
        </Link>
      );
    case "connector":
      return (
        <Link
          href={`/sources/plug?bot=${encodeURIComponent(botName)}`}
          className="text-accent-text underline"
        >
          Plug a source
        </Link>
      );
    default:
      return (
        <Link href="/triggers" className="text-accent-text underline">
          Set up in Automations
        </Link>
      );
  }
}

function ScheduleRow({
  teamID,
  botName,
  schedule,
}: {
  teamID: string;
  botName: string;
  schedule: SetupSchedule;
}) {
  const queryClient = useQueryClient();
  const addToast = useUIStore((s) => s.addToast);
  const [cron, setCron] = useState(schedule.cron);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  // A keepalive schedule relaunches on an interval and has no cron to edit.
  const interval = schedule.interval_seconds ?? 0;
  const keepalive = interval > 0;
  const dirty = !keepalive && cron.trim() !== schedule.cron;
  const human = cron.trim() ? humanizeCron(cron.trim()) : null;

  const save = async (patch: { cron?: string; disabled?: boolean }, done: string) => {
    setBusy(true);
    setErr(null);
    try {
      await updateTeamSchedule(teamID, schedule.id, patch);
      addToast(done, "success");
      invalidateBotSetup(queryClient, teamID, botName);
      void queryClient.invalidateQueries({ queryKey: ["team-schedules", teamID] });
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <li className="space-y-1 rounded-md border border-border-default bg-surface-2 px-2 py-1.5">
      <div className="flex flex-wrap items-center gap-2 text-xs">
        <Badge variant="info" size="sm">
          schedule
        </Badge>
        {keepalive ? (
          <span className="font-mono text-fg-default">every {interval} s (keepalive)</span>
        ) : (
          <Input
            type="text"
            value={cron}
            onChange={(e) => setCron(e.target.value)}
            aria-label={`Cron for the schedule ${schedule.repo_full_name || schedule.id}`}
            size="sm"
            className="w-32 font-mono"
          />
        )}
        <span className="text-fg-muted">{schedule.timezone || "UTC"}</span>
        {schedule.repo_full_name && (
          <span className="font-mono text-fg-muted">{schedule.repo_full_name}</span>
        )}
        <Badge variant={schedule.enabled ? "success" : "warning"} size="sm">
          {schedule.enabled ? "active" : "not active"}
        </Badge>
        {dirty && (
          <Button
            variant="secondary"
            size="sm"
            disabled={busy || !cron.trim()}
            onClick={() => void save({ cron: cron.trim() }, "Schedule updated")}
          >
            Save
          </Button>
        )}
        {!schedule.enabled && (
          <Button
            variant="primary"
            size="sm"
            disabled={busy}
            loading={busy}
            onClick={() => void save({ disabled: false }, "Schedule activated")}
          >
            Activate
          </Button>
        )}
      </div>
      <p className="text-caption text-fg-muted">
        {keepalive
          ? `Relaunches every ${interval} s`
          : human
            ? `Runs ${human}`
            : "Runs on a cron cadence"}
        {schedule.next_run_at ? ` · next ${formatDateTime(schedule.next_run_at)}` : ""}
      </p>
      {schedule.last_error && (
        <InlineBanner tone="warning" layout="inline" title="Last tick failed">
          {schedule.last_error}
        </InlineBanner>
      )}
      {err && (
        <InlineBanner tone="danger" layout="inline">
          {err}
        </InlineBanner>
      )}
    </li>
  );
}
