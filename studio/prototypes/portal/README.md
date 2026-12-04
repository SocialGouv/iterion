# Portail P0 — banc comparatif

Prototype expérimental pour [#4103](https://github.com/SocialGouv/iterion/issues/4103).
Le [lot riche](../../../docs/agents/orientation/portal-rich-surfaces.md) ajoute
une configuration de bot et un tableau d’équipe à `/?suite=rich&variant=json`
(ou `variant=native`). Le sélecteur conserve les données entre les renderers.
Le [bilan et la décision](../../../docs/agents/orientation/portal-prototype.md)
distinguent ce qui est exécuté de ce qui reste à intégrer.

Depuis la racine du worktree :

```sh
devbox run -- corepack pnpm install --frozen-lockfile
devbox run -- corepack pnpm -C studio prototype:portal
# Ouvrir http://127.0.0.1:5193
```

Choisir un fichier local, saisir une mission, préciser le public et l’angle,
puis approuver le rapport. La synthèse est une fixture : le fichier n’est ni
envoyé à un serveur, ni analysé. Chaque lien d’assemblage redémarre le scénario.

Quatre assemblages, deux axes : composants de conversation Studio ou
assistant-ui ; WizardForm ou json-render pour les surfaces. Les quatre
réemploient le convertisseur d’événements `messagesFromEvents`, le rendu
Markdown et les primitives de design Studio. Le scénario déterministe est
un double de test partagé, **pas** un nouveau harness ou une API de portail.

## Vérifier et mesurer

```sh
devbox run -- corepack pnpm -C studio exec playwright install chromium
devbox run -- corepack pnpm -C studio prototype:portal:check
devbox run -- corepack pnpm -C studio prototype:portal:measure
devbox run -- corepack pnpm -C studio prototype:portal:measure --rich
```

`prototype:portal:check` exécute le typecheck propre au prototype, son lint et
les parcours Chromium. Le `task check` général ne couvre pas à lui seul ces
fichiers hors `src` ; il reste dû pour le dépôt.

`measure` construit séparément les quatre variantes, vérifie les modules
présents/absents et somme les fichiers JS/CSS gzip niveau 9. Résultats,
journaux et captures dans `.iterion/portal-p0/` (ignoré par Git). Les tailles
sont celles de ces assemblages complets, pas des coûts réseau au premier
affichage ni des incréments mesurés dans le Studio de production.

Les dépendances sont épinglées en devDependencies ; aucun import dans
l’application de production. Pas de proxy API dans le serveur du banc.
`PORTAL_VARIANT=native|assistant|json|combined` fixe un build à une variante ;
le mode par défaut `all` sert la comparaison interactive. `PORTAL_SURFACE`
sépare `simple`, `rich` ou `all` ; les mesures fixent ce paramètre pour exclure
l’autre parcours. Les builds riches utilisent seulement `native` et `json`.

Dans le lot riche : modifier les champs, injecter un conflit, trier les agents,
demander puis confirmer une action, injecter une mise à jour ou une révocation.
« Explorer la composition JSON » permet de modifier la présentation à chaud ;
les données et commandes restent détenues par le même driver de simulation.

## Limites intentionnelles

- État de scénario en mémoire : un remontage conserve les événements,
  un rechargement repart à zéro. Aucune preuve de persistance serveur/cloud.
- Les brouillons locaux sont observés séparément du transcript accepté.
- Les erreurs sont injectées avant acceptation ; pas de panne après effet
  ou de preuve d’idempotence distribuée.
- Les types de données reprennent ceux de Studio ; le driver reste une
  fixture, pas une exécution réelle de `.bot`.
- Pas de génération JSON par un modèle : le test couvre le renderer et le
  catalogue, pas la fiabilité d’une génération de surfaces.
