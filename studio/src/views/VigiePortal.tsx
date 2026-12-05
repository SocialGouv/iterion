import { useEffect, useState } from "react";
import { Link, useLocation, useSearch } from "wouter";

import { listEditorShares, type EditorShare } from "@/api/configEditor";
import { canEditConfigShares, hasOrgRole, hasRole, useAuth } from "@/auth/AuthContext";
import { BrandWordmark, Button, Card, InlineBanner, Spinner } from "@/components/ui";
import { ThemeToggle } from "@/components/ui/ThemeToggle";
import { managesTeam } from "@/hooks/useTenantSubject";
import { errorMessage } from "@/lib/errorHints";
import { LegalLinks } from "@/views/Legal/LegalLinks";
import { ShareEditor } from "@/views/configEditorShell/ShareEditor";

export function veillePath(team: string, share?: string): string {
  const query = new URLSearchParams({ team });
  if (share) query.set("share", share);
  return `/veilles?${query}`;
}

/** A task-oriented entrance to the SAME share editor and server commands. */
export default function VigiePortal() {
  const { activeTeamID, activeTeam, activeRole, orgs, user, selectTeam, signOut } = useAuth();
  const search = useSearch();
  const [, navigate] = useLocation();
  const params = new URLSearchParams(search);
  const requestedTeam = params.get("team") || activeTeamID;
  const shareID = params.get("share");
  const [switchError, setSwitchError] = useState<string | null>(null);
  const [switching, setSwitching] = useState(false);
  const eligible = orgs.flatMap(org => org.teams.filter(team => hasOrgRole(org.org_role || null, "admin") || canEditConfigShares(team.role, !!user?.is_super_admin)));
  const selectable = orgs.flatMap(org => org.teams).filter(team => eligible.some(item => item.team_id === team.team_id) || hasRole(team.role, "viewer"));
  const operator = managesTeam(orgs, !!user?.is_super_admin, activeTeamID ?? "");
  const mismatch = requestedTeam !== activeTeamID;
  async function switchTo(team: string, preserveShare = false) {
    setSwitchError(null); setSwitching(true);
    try {
      await selectTeam(team);
      navigate(eligible.some(item => item.team_id === team) ? veillePath(team, preserveShare ? shareID ?? undefined : undefined) : "/");
    } catch (error) { setSwitchError(errorMessage(error)); }
    finally { setSwitching(false); }
  }
  return <div className="flex min-h-screen flex-col bg-surface-0 text-fg-default">
    <header className="flex flex-wrap items-center justify-between gap-3 border-b border-border-subtle px-4 py-3 sm:px-6">
      <div className="flex items-center gap-3"><BrandWordmark /><span className="text-sm font-medium">Mes veilles</span></div>
      <div className="flex flex-wrap items-center gap-3">
        {selectable.length > 1 || (selectable.length === 1 && selectable[0]?.team_id !== activeTeamID) ? <label className="text-sm">Équipe <select aria-label="Équipe" disabled={switching} value={selectable.some(team => team.team_id === activeTeamID) ? activeTeamID ?? "" : ""} onChange={event => void switchTo(event.target.value)} className="rounded border border-border-control bg-surface-1 p-2">
          <option value="" disabled>Choisir une équipe</option>{selectable.map(team => <option key={team.team_id} value={team.team_id}>{team.team_name}</option>)}
        </select></label> : <span className="text-sm text-fg-muted">{activeTeam?.team_name}</span>}
        <ThemeToggle /><Button variant="secondary" size="sm" onClick={() => void signOut()}>Se déconnecter</Button>
      </div>
    </header>
    <main className="mx-auto w-full max-w-4xl flex-1 space-y-8 px-4 py-8 sm:px-6 sm:py-10">
      {switchError && <InlineBanner tone="danger" title="Équipe inaccessible">{switchError}</InlineBanner>}
      {mismatch ? <InlineBanner tone="warning" title="Cette veille appartient à une autre équipe">
        {eligible.some(team => team.team_id === requestedTeam) ? <Button disabled={switching} onClick={() => void switchTo(requestedTeam!, true)}>Ouvrir l’équipe de cette veille</Button> : "Ce lien ne correspond pas à une équipe accessible. Demandez un accès à son responsable."}
      </InlineBanner> : !activeTeamID || (!operator && !canEditConfigShares(activeRole, !!user?.is_super_admin)) ? <InlineBanner tone="warning" title="Accès à demander">Un responsable doit vous donner accès aux configurations partagées de cette équipe.</InlineBanner> :
        <Veilles key={activeTeamID} teamID={activeTeamID} shareID={shareID} operator={operator} />}
    </main>
    <footer className="border-t border-border-subtle px-4 py-2"><LegalLinks /></footer>
  </div>;
}

export function Veilles({ teamID, shareID, operator }: { teamID: string; shareID: string | null; operator: boolean }) {
  const [shares, setShares] = useState<EditorShare[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [retry, setRetry] = useState(0);
  useEffect(() => {
    let cancelled = false;
    listEditorShares(teamID).then(list => {
      if (!cancelled) { setShares(list.filter(share => share.bot_id === "feed-watch")); setError(null); }
    }).catch(error => { if (!cancelled) setError(errorMessage(error)); });
    return () => { cancelled = true; };
  }, [teamID, retry]);
  if (error) return <InlineBanner tone="danger" title="Impossible de charger vos veilles">{error}<Button onClick={() => setRetry(value => value + 1)}>Réessayer</Button></InlineBanner>;
  if (!shares) return <div role="status" className="flex items-center gap-2"><Spinner />Chargement de vos veilles…</div>;
  const selected = shareID ? shares.find(share => share.id === shareID) : shares.length === 1 ? shares[0] : undefined;
  if (shareID && !selected) return <InlineBanner tone="warning" title="Veille indisponible">Ce lien a expiré ou cette veille n’est plus partagée avec votre équipe. <Link href={veillePath(teamID)}>Voir mes veilles</Link></InlineBanner>;
  return <>
    {selected ? <>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div><h1 className="text-xl font-semibold">{selected.label || selected.category || "Ma veille"}</h1><p className="text-sm text-fg-muted">Améliorez la consigne avec Vigie, comparez son effet, puis approuvez.</p></div>
        {shares.length > 1 && <Link className="text-sm underline" href={veillePath(teamID)}>Changer de veille</Link>}
      </div>
      <ShareEditor key={`${teamID}:${selected.id}`} teamID={teamID} share={selected} surface="conversation" />
    </> : <>
      <h1 className="text-xl font-semibold">Quelle veille souhaitez-vous améliorer ?</h1>
      {shares.length === 0 ? <Card>Aucune veille n’est encore partagée avec cette équipe. Demandez à un responsable de la rendre accessible.</Card> : <div className="grid gap-3 sm:grid-cols-2">{shares.map(share => <Card key={share.id}><Link className="block p-2" href={veillePath(teamID, share.id)}><span className="font-medium">{share.label || share.category || "Veille"}</span><p className="mt-1 text-sm text-fg-muted">{share.read_only ? "Consulter cette veille" : "Améliorer avec Vigie"}</p></Link></Card>)}</div>}
    </>}
    {operator && <div className="border-t border-border-subtle pt-4 text-sm"><Link className="underline" href={`/config-editor?${new URLSearchParams({ bot: "feed-watch", ...(selected ? { share: selected.id } : {}) })}`}>Ouvrir dans le Studio</Link><p className="text-fg-muted">Configuration complète et outils opérateur.</p></div>}
  </>;
}
