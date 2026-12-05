import { lazy, Suspense, useCallback, useEffect, useRef, useState } from "react";
import { approveEditorialTurn, listEditorialTurns, startEditorialTurn, type EditorialContext, type EditorialTurn } from "@/api/configEditor";
import { ApiError } from "@/api/client";
import { Button, Card, InlineBanner, Spinner } from "@/components/ui";
import { ErrorBoundary } from "@/components/shared/ErrorBoundary";
import { errorMessage } from "@/lib/errorHints";
import { NativeEditorialCards } from "./EditorialCards";

const JsonEditorialCards = lazy(() => import("./JsonEditorialCards"));
const working = (turn: EditorialTurn) => ["queued", "running"].includes(turn.status);
interface Props {
  teamID: string; shareID: string; sha: string; baseline: string; draft: string;
  readOnly: boolean; onChange: (value: string) => void; onReload: () => Promise<void>;
}
export function EditorialThread({ teamID, shareID, sha, baseline, draft, readOnly, onChange, onReload }: Props) {
  const [turns, setTurns] = useState<EditorialTurn[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [message, setMessage] = useState("");
  const [sample, setSample] = useState("");
  const [busy, setBusy] = useState(false);
  const [waiting, setWaiting] = useState(false);
  const [error, setError] = useState("");
  const [denied, setDenied] = useState(false);
  const [stale, setStale] = useState(false);
  const [receipt, setReceipt] = useState("");
  const lock = useRef(false);
  const pending = useRef<string | null>(null);
  const retry = useRef<Omit<EditorialContext, "baseline"> | null>(null);
  const restored = useRef(false);
  const callbacks = useRef({ onChange, sha, draft, baseline });
  useEffect(() => { callbacks.current = { onChange, sha, draft, baseline }; }, [onChange, sha, draft, baseline]);
  const handleError = useCallback((err: unknown) => {
    if (err instanceof ApiError && [401, 403, 404].includes(err.status)) setDenied(true);
    if (err instanceof ApiError && err.status === 409) setStale(true);
    setError(errorMessage(err));
  }, []);
  const readSequence = useRef(0);
  const appliedSequence = useRef(0);
  const refresh = useCallback(async () => {
    const sequence = ++readSequence.current;
    try {
      const response = await listEditorialTurns(teamID, shareID);
      // A newer pending request must not starve a slow but current response.
      // Only a response already applied (or cleanup) supersedes this one.
      if (sequence < appliedSequence.current) return;
      appliedSequence.current = sequence;
      setTurns(response.turns);
      setLoaded(true);
      const last = response.turns[response.turns.length - 1];
      if (last && ((!restored.current && !last.approved_sha && callbacks.current.draft === callbacks.current.baseline) || pending.current === last.id) && last.context.sha === callbacks.current.sha) {
        if (last.result) {
          callbacks.current.onChange(last.result.editorial);
          pending.current = null; setWaiting(false);
        } else if (!restored.current) {
          callbacks.current.onChange(last.context.draft);
          if (working(last)) { pending.current = last.id; setWaiting(true); }
        }
        setSample(last.context.sample);
      }
      const active = response.turns.find(turn => turn.id === pending.current);
      if (active && !working(active)) { pending.current = null; setWaiting(false); }
      restored.current = true;
    } catch (err) {
      if (sequence < appliedSequence.current) return;
      appliedSequence.current = sequence;
      handleError(err);
    }
  }, [teamID, shareID, handleError]);
  useEffect(() => { void refresh(); return () => { appliedSequence.current = ++readSequence.current; }; }, [refresh]);
  const running = !denied && turns.some(working);
  useEffect(() => {
    if (denied || (!running && !waiting)) return;
    const timer = window.setInterval(() => { void refresh(); }, 1800);
    return () => window.clearInterval(timer);
  }, [running, waiting, denied, refresh]);
  const disabled = readOnly || denied || stale || busy || running || waiting || !loaded;
  const last = turns[turns.length - 1];
  const preview = last?.context.operation === "preview" && last.result ? last : undefined;
  const alreadyApproved = !!preview?.approved_sha && preview.context.draft === baseline && draft === baseline;
  const previewMatches = preview && preview.context.sha === sha && preview.context.draft === draft && preview.context.sample === sample;
  async function send(operation: "propose" | "preview") {
    if (lock.current || disabled) return;
    lock.current = true; setBusy(true); setError(""); setReceipt("");
    const input: Omit<EditorialContext, "baseline"> = { operation, sha, draft, message: operation === "propose" ? message : "", sample: operation === "preview" ? sample : "", parent_id: last?.result ? last.id : undefined, request_id: "" };
    const previous = retry.current;
    input.request_id = previous && JSON.stringify({ ...previous, request_id: "" }) === JSON.stringify(input) ? previous.request_id : crypto.randomUUID();
    retry.current = input;
    try {
      const result = await startEditorialTurn(teamID, shareID, input);
      pending.current = result.id; setWaiting(true);
      retry.current = null;
      if (operation === "propose") setMessage("");
      await refresh();
    } catch (err) { handleError(err); }
    finally { lock.current = false; setBusy(false); }
  }
  async function approve() {
    if (lock.current || disabled || !previewMatches || !preview) return;
    lock.current = true; setBusy(true); setError("");
    try {
      const result = await approveEditorialTurn(teamID, shareID, preview.id);
      setReceipt(result.sha);
      await onReload(); await refresh();
    } catch (err) {
      handleError(err);
      // A transport failure can follow a successful forge commit. Never retry
      // with a fresh SHA behind the user's back; require a read and comparison.
      setStale(true);
    } finally { lock.current = false; setBusy(false); }
  }
  const cards = { baseline, draft, disabled, onChange, preview };
  const renderTurn = (turn: EditorialTurn) => <li key={turn.id} className="border-l-2 border-border-default py-1 pl-4 sm:pl-5">
        <p className="text-xs text-fg-muted">{new Date(turn.created_at).toLocaleString()} · {turn.context.operation === "propose" ? "Votre demande" : "Votre essai sur un extrait"}</p>
        <p className="mt-2 whitespace-pre-wrap text-sm leading-relaxed">{turn.context.message || "Comparer l’effet des deux consignes sur le même exemple."}</p>
        {turn.result ? <div className="mt-4 space-y-2"><p className="text-sm font-semibold">Vigie</p><p className="whitespace-pre-wrap text-sm leading-relaxed">{turn.result.explanation}</p></div> : <p className="mt-3 text-sm text-fg-muted">{working(turn) ? "Vigie prépare sa réponse…" : "Ce tour n’a pas produit de réponse exploitable. Vous pouvez réessayer."}</p>}
        {turn.result && turn.context.operation === "propose" && <Button variant="secondary" className="mt-4 min-h-11" disabled={disabled} onClick={() => onChange(turn.result!.editorial)}>Reprendre cette proposition</Button>}
        {turn.approved_sha && <p className="mt-2 text-xs text-success-fg">Approbation enregistrée · {turn.approved_sha.slice(0, 12)}</p>}
        <details className="mt-4 text-xs text-fg-muted"><summary className="cursor-pointer py-2">Retrouver le contexte de ce tour</summary><p className="mt-2 whitespace-pre-wrap leading-relaxed">Consigne essayée : {turn.context.draft}</p>{turn.result && <p className="mt-2 whitespace-pre-wrap leading-relaxed">Proposition : {turn.result.editorial}</p>}{turn.context.sample && <p className="mt-2 whitespace-pre-wrap leading-relaxed">Extrait : {turn.context.sample}</p>}</details>
      </li>;
  return <section aria-label="Améliorer la veille" className="flex flex-col gap-6 sm:gap-8">
    <div><h2 className="text-lg font-semibold">Améliorer la consigne avec Vigie</h2>
      <p className="mt-2 text-sm leading-relaxed text-fg-muted">Décrivez le résultat attendu, comparez la proposition puis essayez-la avant de l’approuver.</p>
      <details className="mt-2 text-xs text-fg-muted"><summary className="cursor-pointer py-2">Qui peut voir ces échanges ?</summary><p className="mt-1 leading-relaxed">Ces échanges sont rattachés à votre compte et restent consultables par les opérateurs autorisés. La consigne approuvée s’applique à la veille partagée.</p></details>
    </div>
    {readOnly && <InlineBanner tone="info" title="Consultation uniquement">Vos droits permettent de consulter ce fil, pas de lancer l’assistance ni d’approuver.</InlineBanner>}
    {error && <InlineBanner tone="danger" title="L’action n’a pas pu être confirmée">{error}{!stale && !denied && <Button variant="secondary" onClick={() => void refresh()}>Actualiser le fil</Button>}</InlineBanner>}
    {stale && <InlineBanner tone="warning" title="Relire la configuration avant de continuer">Une modification concurrente ou une réponse perdue demande une vérification. Votre brouillon reste visible pour comparaison.
      <Button variant="secondary" onClick={async () => { try { await onReload(); setStale(false); setError(""); await refresh(); } catch (err) { handleError(err); } }}>Relire la configuration</Button>
    </InlineBanner>}
    {receipt && <InlineBanner tone="success" title="Consigne approuvée">Révision {receipt.slice(0, 12)}. Elle sera lue lors d’une prochaine exécution ; aucune veille n’a été publiée par cette approbation.</InlineBanner>}
    <ol aria-label="Fil des échanges" className="flex flex-col gap-6 sm:gap-8" aria-live="polite">
      {turns.length > 3 && <li><details><summary className="cursor-pointer text-sm text-fg-muted">{turns.length - 3} échanges précédents</summary><ol className="mt-3 flex flex-col gap-3">{turns.slice(0, -3).map(renderTurn)}</ol></details></li>}
      {turns.slice(-3).map(renderTurn)}
    </ol>
    {!loaded && !error && <Spinner />}
    <Card className="sm:p-6"><label className="mb-3 block text-sm font-medium">Quel résultat souhaitez-vous améliorer ?
      <textarea className="mt-3 min-h-24 w-full rounded border border-border-control bg-surface-0 p-3 leading-relaxed" value={message} onChange={e => setMessage(e.target.value)} disabled={disabled} maxLength={4000} placeholder="La veille est trop généraliste. Privilégie des exemples applicables à notre équipe…" />
    </label><Button variant="primary" className="min-h-11" disabled={disabled || !message.trim()} onClick={() => void send("propose")}>Proposer une amélioration</Button>
    <p className="mt-2 text-xs text-fg-muted">Chaque demande et chaque aperçu lancent une exécution IA, soumise aux quotas de votre équipe.</p></Card>
    <ErrorBoundary area="Editorial cards" fallback={<NativeEditorialCards {...cards} />}><Suspense fallback={<NativeEditorialCards {...cards} />}><JsonEditorialCards {...cards} /></Suspense></ErrorBoundary>
    <Card className="sm:p-6"><label className="mb-3 block text-sm font-medium">Un extrait représentatif pour essayer
      <textarea className="mt-3 min-h-28 w-full rounded border border-border-control bg-surface-0 p-3 leading-relaxed" value={sample} onChange={e => setSample(e.target.value)} disabled={disabled} maxLength={24000} placeholder="Collez le texte d’un article ou d’une veille. Les liens ne seront pas consultés." />
    </label><Button variant="secondary" className="min-h-11" disabled={disabled || !sample.trim() || !draft.trim()} onClick={() => void send("preview")}>Prévisualiser l’effet</Button></Card>
    <div className="sm:sticky sm:bottom-0 flex flex-wrap items-center justify-between gap-4 border-t border-border-subtle bg-surface-0 py-4">
      <p className="text-xs text-fg-muted">{alreadyApproved ? "Cette consigne est déjà approuvée." : preview && !previewMatches ? "Le brouillon ou l’extrait a changé : refaites l’aperçu." : "Approuver met à jour la consigne partagée. Aucun envoi immédiat."}</p>
      <Button variant="primary" className="min-h-11" disabled={disabled || !previewMatches || draft === baseline} loading={busy} onClick={() => void approve()}>Approuver cette consigne</Button>
    </div>
  </section>;
}
