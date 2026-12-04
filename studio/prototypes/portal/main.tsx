import { lazy, Suspense, useState, useSyncExternalStore } from "react";
import { createRoot } from "react-dom/client";
import AttachmentFieldInput, { type AttachmentValue } from "@/components/Runs/AttachmentFieldInput";
import { Button } from "@/components/ui/Button";
import { createScenario } from "./scenario";
import "./style.css";

declare const __PORTAL_VARIANT__: string;
const requested = new URLSearchParams(location.search).get("variant") ?? "native";
const variant = __PORTAL_VARIANT__ === "all" ? requested : __PORTAL_VARIANT__;
// Compile-time variant folds permit independent, comparable production builds.
const chat = __PORTAL_VARIANT__ === "assistant" || __PORTAL_VARIANT__ === "combined" || (__PORTAL_VARIANT__ === "all" && ["assistant", "combined"].includes(variant));
const rich = __PORTAL_VARIANT__ === "json" || __PORTAL_VARIANT__ === "combined" || (__PORTAL_VARIANT__ === "all" && ["json", "combined"].includes(variant));
const Chat = chat ? lazy(() => import("./assistant-chat")) : lazy(() => import("./native-chat"));
const Surface = rich ? lazy(() => import("./json-surface")) : lazy(() => import("./native-surface"));
const scenario = createScenario();

function App() {
  const state = useSyncExternalStore(scenario.subscribe, scenario.getSnapshot);
  const [attachment, setAttachment] = useState<AttachmentValue | null>(null);
  const [mount, setMount] = useState(0);
  const [probe, setProbe] = useState(false);
  return <main className="p0-shell">
    <header><span className="eyebrow">iterion / prototype P0</span><h1>Une veille, quatre assemblages</h1><p>Banc UI déterministe · aucun LLM, téléversement serveur ni stockage durable. Le fichier est sélectionné localement ; la synthèse est une fixture.</p></header>
    <a href="/?suite=rich&variant=json">Explorer les pages de configuration et de suivi d’équipe →</a>
    <nav aria-label="Assemblages">{[ ["native", "Iterion"], ["assistant", "assistant-ui + iterion"], ["json", "iterion + json-render"], ["combined", "assistant-ui + json-render"] ].map(([key, label]) =>
      <a key={key} href={`/?variant=${key}`} aria-current={variant === key ? "page" : undefined}>{label}</a>)}
    </nav>
    <div className="workspace">
      <section className="mission-panel"><h2>Document de référence</h2>
        <AttachmentFieldInput field={{ name: "reference", type: "file", description: "Un document de travail pour préparer la veille" }} value={attachment} serverLimits={null} disabled={state.phase !== "ready"} onChange={next => { setAttachment(next); scenario.stage(next?.error ? null : next?.file ?? null); }} />
        <div className="phase" role="status">{({ready:"Prêt à recevoir une mission",streaming:"Analyse en cours…",parameters:"À vous : préciser le rapport",approval:"À vous : valider le rapport",done:"Rapport approuvé"})[state.phase]}</div>
        {state.error && <p role="alert">{state.error}</p>}
        <Suspense fallback={<p>Chargement des composants…</p>}><div key={mount} className="bench-content"><Chat scenario={scenario} state={state} /><div className="surface"><Surface scenario={scenario} state={state} /></div></div></Suspense>
      </section>
      <aside><h2>Conditions identiques</h2><dl><dt>Conversation</dt><dd>{chat ? "assistant-ui ExternalStoreRuntime" : "Composants Studio réemployés"}</dd><dt>Surfaces</dt><dd>{rich ? "json-render + composants iterion" : "WizardForm + Button iterion"}</dd><dt>Événements</dt><dd>RunEvent → messagesFromEvents</dd></dl>
        <h2>Épreuves</h2><div className="probe-controls">
          <Button onClick={() => scenario.toggleOffline()} aria-pressed={state.offline}>{state.offline ? "Reconnecter" : "Simuler une coupure"}</Button>
          <Button onClick={() => scenario.failNext()} disabled={state.failNext}>{state.failNext ? "Échec armé" : "Faire échouer la prochaine action"}</Button>
          <Button onClick={() => setMount(value => value + 1)}>Remonter l’interface</Button>
          <Button disabled={state.phase !== "done"} onClick={() => { scenario.approve(); setProbe(true); }}>Rejouer une approbation obsolète</Button>
        </div><p className="note">Le remontage conserve l’état du scénario en mémoire, pas les brouillons locaux des composants. Recharger la page recommence tout.</p>
        {probe && <p>Résultat du rejeu visible dans le journal.</p>}
        <details><summary>Journal des commandes ({state.commands.length})</summary><ol aria-label="Commandes">{state.commands.map((command, index) => <li key={index}>{command.kind} · {command.accepted ? "acceptée" : "refusée"} · {command.detail}</li>)}</ol></details>
      </aside>
    </div>
  </main>;
}
createRoot(document.getElementById("root")!).render(<App />);
