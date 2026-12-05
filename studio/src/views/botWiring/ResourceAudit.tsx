import { useState } from "react";
import { useInfiniteQuery } from "@tanstack/react-query";
import { listTeamAudit } from "@/api/audit";
import { FeatureUnavailableError } from "@/api/client";
import { Button, InlineBanner } from "@/components/ui";
import { formatDateTime } from "@/lib/format";

/** The server filters before paging; no client-side scan of the team's audit log. */
export default function ResourceAudit({ teamID, target, targetID, canManage }: {
  teamID: string; target: string; targetID: string; canManage: boolean;
}) {
  const [open, setOpen] = useState(false);
  const query = useInfiniteQuery({
    queryKey: ["wiring-audit", teamID, target, targetID],
    queryFn: async ({ pageParam }) => {
      const page = await listTeamAudit(teamID, { target, target_id: targetID, limit: 25, offset: pageParam });
      // Older servers ignore unknown query fields. Never render their unscoped page.
      if ((page.events ?? []).some((e) => e.target !== target || e.target_id !== targetID || e.tenant_id !== teamID)) {
        throw new Error("This server did not scope the audit response to the selected resource.");
      }
      return page;
    },
    initialPageParam: 0,
    getNextPageParam: (last) => (last.events ?? []).length === 25 ? last.next_offset : undefined,
    enabled: canManage && open && !!targetID,
  });
  return <details className="border-t border-border-subtle py-3" onToggle={(e) => setOpen(e.currentTarget.open)}>
    <summary className="cursor-pointer py-2 text-sm font-medium">Audit de cette ressource
      {query.isError && <span role="status" className="ml-2 text-warning-fg">Indisponible</span>}
    </summary>
    <div className="mt-3 space-y-3 text-sm">
      <p className="text-fg-muted">Historique des opérations enregistrées sur cette ressource, dans cette équipe. Ce journal ne reconstitue pas les anciennes valeurs ni la configuration utilisée par un run.</p>
      {!canManage ? <p>Réservé aux administrateurs de l’équipe.</p> : <>
        {query.isPending && <p>Chargement de l’historique…</p>}
        {query.isError && <InlineBanner tone="warning" layout="inline">
          {query.error instanceof FeatureUnavailableError ? "Le journal d’audit n’est pas disponible sur ce serveur." : "Impossible de charger l’audit de cette ressource."}
          <Button size="sm" variant="secondary" onClick={() => void query.refetch()}>Réessayer</Button>
        </InlineBanner>}
        {query.data && <ul className="divide-y divide-border-subtle">{query.data.pages.flatMap((p) => p.events ?? []).map((e) => <li key={e.id} className="py-3 space-y-1">
          <div className="font-medium break-words">{e.action}</div>
          <div className="text-xs text-fg-muted">{formatDateTime(e.created_at)} · {e.actor_id || e.actor_kind || "Acteur non renseigné"}</div>
        </li>)}</ul>}
        {query.isSuccess && query.data.pages.every((p) => !p.events?.length) && <p>Aucune opération enregistrée dans le journal disponible.</p>}
        {query.hasNextPage && <Button variant="secondary" disabled={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()}>Charger la suite</Button>}
      </>}
    </div>
  </details>;
}
