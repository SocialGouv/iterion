import { useState } from "react";
import { Link } from "wouter";

import type { BotSetup } from "@/api/botSetup";
import { Badge, Button } from "@/components/ui";
import { formatDateTime } from "@/lib/format";
import { DeliveriesDrawer } from "@/views/teams/tabs/webhooks/DeliveriesDrawer";

/** First run: the proof the wiring works — the last run, or the event the
 *  bot waits for, and a contained test run either way. */
export default function FirstRunStep({
  setup,
  teamID,
  canTest,
  testOpen,
  onToggleTest,
}: {
  setup: BotSetup;
  teamID: string;
  canTest: boolean;
  testOpen: boolean;
  onToggleTest: () => void;
}) {
  const r = setup.first_run;
  const webhooks = setup.triggers.webhooks;
  const deliveries = webhooks
    .map((w) => w.last_delivery_at)
    .filter(Boolean)
    .sort();
  const lastDelivery = deliveries[deliveries.length - 1];
  const [deliveriesOpen, setDeliveriesOpen] = useState(false);
  const firstHook = webhooks[0];
  return (
    <>
      {r.last_run ? (
        <p className="flex flex-wrap items-center gap-2 text-xs text-fg-muted">
          Last run
          <Link href={`/runs/${encodeURIComponent(r.last_run.id)}`} className="font-mono text-accent-text underline">
            {r.last_run.id}
          </Link>
          <Badge
            variant={
              r.last_run.status === "finished"
                ? "success"
                : r.last_run.status === "failed" || r.last_run.status === "cancelled"
                  ? "danger"
                  : "info"
            }
            size="sm"
          >
            {r.last_run.status}
          </Badge>
          {r.last_run.started_at && <span>started {formatDateTime(r.last_run.started_at)}</span>}
        </p>
      ) : (
        <p className="text-xs text-fg-muted">
          Waiting for the first event — no run in the last {r.window_days} days
          {lastDelivery ? `, last delivery ${formatDateTime(lastDelivery)}` : ""}.
        </p>
      )}
      <div className="flex flex-wrap gap-2">
        <Button
          variant={r.last_run ? "secondary" : "primary"}
          size="sm"
          disabled={!canTest}
          aria-expanded={testOpen}
          onClick={onToggleTest}
        >
          {testOpen ? "Close test" : "Test run"}
        </Button>
        {firstHook && (
          <Button variant="ghost" size="sm" onClick={() => setDeliveriesOpen(true)}>
            Deliveries
          </Button>
        )}
      </div>
      {deliveriesOpen && firstHook && (
        <DeliveriesDrawer
          teamID={teamID}
          webhook={firstHook}
          onClose={() => setDeliveriesOpen(false)}
        />
      )}
    </>
  );
}
