import { lazy, Suspense, useState, useSyncExternalStore } from "react";
import { createRoot } from "react-dom/client";
import { Button } from "@/components/ui/Button";
import { Tabs } from "@/components/ui/Tabs";
import { Badge } from "@/components/ui/Badge";
import { createRichModel } from "./rich-model";
import "./style.css";
declare const __PORTAL_VARIANT__: string;
const frozen = __PORTAL_VARIANT__;
const Native = frozen === "json" ? null : lazy(() => import("./rich-native"));
const Json = frozen === "native" ? null : lazy(() => import("./rich-json"));
const model = createRichModel();
function App() {
  const view = useSyncExternalStore(model.subscribe, model.getSnapshot);
  const [renderer, setRenderer] = useState(new URLSearchParams(location.search).get("variant") === "json" ? "json" : "native");
  const [page, setPage] = useState<"config" | "team">("config");
  const [mount, setMount] = useState(0);
  const current = frozen === "all" ? renderer : frozen;
  const Surface = current === "json" ? Json! : Native!;
  return <main className="p0-shell rich-shell">
    <header><span className="eyebrow">iterion / laboratoire des interfaces</span><h1>Un bot à configurer. Une équipe à suivre.</h1><p>Deux compositions, les mêmes composants Studio et les mêmes données. Simulation locale : aucun agent actif, aucun enregistrement serveur.</p><a className="back-link" href="/">← Parcours conversationnel P0</a></header>
    <div className="rich-toolbar"><div className="rich-actions" aria-label="Moteur de rendu">
      <Button disabled={frozen !== "all"} aria-pressed={current === "native"} onClick={() => setRenderer("native")}>Composants iterion</Button>
      <Button disabled={frozen !== "all"} aria-pressed={current === "json"} onClick={() => setRenderer("json")}>Catalogue json-render</Button>
    </div><Badge size="md" variant={view.readOnly ? "warning" : "info"}>{view.readOnly ? "Lecture seule" : "Édition autorisée"}</Badge></div>
    <Tabs value={page} onValueChange={setPage} items={[{ value: "config", label: "Configuration du bot" }, { value: "team", label: "Équipe permanente" }]} />
    <div className="rich-feedback"><p role="status">{view.notice}</p>{view.error && <p role="alert">{view.error}</p>}</div>
    <Suspense fallback={<p>Chargement de l’interface…</p>}><Surface key={`${page}-${mount}`} model={model} view={view} page={page} /></Suspense>
    <details className="rich-probes" open><summary>Éprouver les deux approches</summary><div className="rich-actions">
      <Button aria-pressed={view.detailed} onClick={() => model.probe("layout")}>{view.detailed ? "Vue compacte" : "Vue détaillée"}</Button>
      <Button onClick={() => model.probe("push")}>Simuler une mise à jour des agents</Button>
      <Button onClick={() => model.probe("remoteConfig")}>Modifier la configuration à distance</Button>
      <Button onClick={() => model.probe("failure")}>Échec de la prochaine commande</Button>
      <Button aria-pressed={view.offline} onClick={() => model.probe("offline")}>{view.offline ? "Reconnecter" : "Couper la connexion"}</Button>
      <Button onClick={() => model.probe("revoke")}>{view.readOnly ? "Rétablir les droits" : "Révoquer les droits"}</Button>
      <Button onClick={() => setMount(value => value + 1)}>Remonter l’interface</Button>
    </div><p className="note">Brouillons, filtres et sélection sont conservés dans le driver commun lors d’un changement de renderer ou d’un remontage. Recharger le navigateur réinitialise la simulation. Les actions attendent une confirmation et vérifient la révision de l’agent.</p>
      <details><summary>Journal des commandes ({view.journal.length})</summary><ol aria-label="Journal des commandes">{view.journal.map((line, index) => <li key={index}>{line}</li>)}</ol></details>
    </details>
  </main>;
}
createRoot(document.getElementById("root")!).render(<App />);
