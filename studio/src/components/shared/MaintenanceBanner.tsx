import { useQuery } from "@tanstack/react-query";

import {
  getMaintenanceNotice,
  maintenanceNoticeQueryKey,
  type MaintenanceNotice,
} from "@/api/maintenance";
import { HeaderBanner } from "@/components/ui/HeaderBanner";
import { useServerInfoStore } from "@/store/serverInfo";

const POLL_INTERVAL_MS = 30_000;

function formatSince(since: string | undefined): string | null {
  if (!since) return null;
  const d = new Date(since);
  if (Number.isNaN(d.getTime())) return null;
  return d.toLocaleString("fr-FR", { dateStyle: "short", timeStyle: "short" });
}

// MaintenanceBanner tells every signed-in user, on every page, that the
// operator's maintenance fence refuses new launches, with its reason. It
// polls GET /api/server/maintenance only where sign-in exists (a local
// studio has no fence), and renders nothing while the fence is disarmed or
// the notice cannot be read — the launch itself still answers 503 with the
// reason then.
export default function MaintenanceBanner() {
  const enabled = useServerInfoStore((s) => s.info?.auth_required ?? false);
  const { data } = useQuery<MaintenanceNotice>({
    queryKey: maintenanceNoticeQueryKey,
    queryFn: getMaintenanceNotice,
    enabled,
    refetchInterval: POLL_INTERVAL_MS,
    refetchIntervalInBackground: false,
  });
  if (!enabled || !data?.fence_launches) {
    return null;
  }
  const since = formatSince(data.since);
  return (
    <HeaderBanner
      tone="warning"
      role="status"
      aria-live="polite"
      className="flex-wrap text-body"
      data-testid="maintenance-banner"
    >
      <span className="font-medium text-warning">
        Maintenance en cours : les nouveaux lancements sont suspendus.
      </span>
      {data.reason && <span className="text-fg-default">Motif : {data.reason}</span>}
      {since && <span className="text-fg-muted">(depuis le {since})</span>}
      <span className="text-fg-muted">Les exécutions déjà lancées continuent.</span>
    </HeaderBanner>
  );
}
