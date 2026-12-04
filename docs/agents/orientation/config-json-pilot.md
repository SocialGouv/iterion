# Configuration JSON — pilote Vigie sur les API existantes

Pilote du 4 décembre 2026, [#4105](https://github.com/SocialGouv/iterion/issues/4105),
suite au [banc de surfaces riches](portal-rich-surfaces.md).

## Essayer sur un serveur iterion

Après livraison de cette branche côté serveur et Studio, ouvrir
`/config-editor?bot=feed-watch&surface=json`, avec un compte qui possède
`config_editor` ou l'administration de l'équipe, et sélectionner un partage
Vigie déjà créé. Le shell restreint des config-editors utilise le même
Workspace et reconnaît aussi `?surface=json`. Retirer ce paramètre revient
au rendu standard ; il ne donne aucun droit supplémentaire.
Dans le pilote, les boutons de présentation permettent de comparer les
deux rendus sans navigation ni perte du brouillon. Une navigation/recharge
complète reste une nouvelle ouverture de l'éditeur, sans persistance locale.

Le bot choisi est **Vigie (`feed-watch`)** : les sources RSS et la consigne
éditoriale d'une catégorie sont déjà déclarées dans son `manifest.yaml`.
La sauvegarde suit le service existant jusqu'à `forge.FileClient`, donc au
commit du fichier de configuration sur la forge configurée. Ce pilote
n'ajoute ni exécution de bot ni nouvelle commande serveur.

Le chemin public `/config/:id#token` reste distinct : ce pilote est celui
**de l'éditeur connecté**, avec son client à cookies existant. Il n'utilise
pas le client Bearer des liens publics.

## Ce qui est réutilisé et ce qui est ajouté

| Responsabilité | Implémentation |
|---|---|
| Identification et droits courants | Session iterion et `canEditConfigShares` existants ; le serveur contrôle chaque requête. |
| Lecture et écriture | `getEditorConfig` / `patchEditorConfig`, projection, allow-list, SHA, `ApplyEdit`, forge et audit existants. |
| Brouillon et commandes | Le même `ShareEditor` possède draft/baseline, save/reset et dialogue de conflit dans les deux rendus. |
| Champs | Les composants `StringField` / `ArrayField` de Studio sont réutilisés tels quels ; nom accessible ajouté au textarea. |
| Composition | Nouveau catalogue `Stack`, `StringField`, `ArrayField`, chargé à la demande ; Context React vers le propriétaire du brouillon, sans copie des données. |
| Cadence et dernières exécutions | Les cartes existantes restent dans le shell ; le pilote ne change pas leurs commandes. |
| Échec de chargement du renderer | L'ErrorBoundary Studio affiche les champs natifs avec le même brouillon. |

La composition est construite depuis la projection et les permissions du
serveur. **Elle n'est pas encore un document UI fourni par le bot**, ni du
JSON généré par un modèle. Aucune spec arbitraire, URL d'action ou credential
n'est fournie au renderer. Cette tranche prouve le raccordement ; elle ne
prétend pas démontrer un gain de maintenance ou d'expressivité supplémentaire.

## Découvertes reversées à l'existant

Ces correctifs profitent aussi au rendu natif :

- Le GET renvoyait une projection **visible**, alors que le client la traitait
  comme intégralement éditable. Le GET expose désormais `allowed_paths` et le
  formulaire retient seulement les feuilles **exactement** accordées. Un
  grant parent n'autorise pas implicitement ses descendants. La protection
  serveur du PATCH était déjà présente.
- Après 409, le client conserve maintenant les permissions du GET frais,
  au lieu de jeter `read_only` et les chemins autorisés. Un champ révoqué
  disparaît, un champ nouvellement accordé est initialisé depuis le serveur,
  les brouillons encore autorisés sont conservés.
- L'overwrite reste parcimonieux : après succès, les feuilles distantes non
  modifiées localement sont conservées dans la vue acceptée.
- Un verrou empêche les doubles sauvegardes ; champs et actions de conflit
  sont bloqués pendant l'écriture. Un refus 403/404 conserve le brouillon
  local mais bloque les nouvelles écritures jusqu'au rechargement.
- Le propriétaire du brouillon est identifié par `(équipe, partage)`.

**Compatibilité de déploiement :** livrer le serveur avant ou avec le Studio.
Un ancien serveur sans `allowed_paths` n'autorise aucun champ dans ce nouveau
client ; pas de déduction de droits à partir de la seule visibilité. La forme
JSON est additive et ne change pas le service de permissions ni ses stores.

## Preuves reproductibles

Depuis la racine du worktree :

```sh
devbox run -- corepack pnpm install --frozen-lockfile
devbox run -- corepack pnpm -C studio exec vitest run src/__tests__/configEditorJson.test.tsx
devbox run -- corepack pnpm -C studio pilot:config:check
devbox run -- task check
```

Playwright lance le vrai serveur de test et le Studio complet, puis ferme
leurs groupes de processus ; aucun orchestrateur maison n’est ajouté. Chromium doit être installé via
`devbox run -- corepack pnpm -C studio exec playwright install chromium`.
Les ports locaux 5194 et 5195 doivent être disponibles. Captures et traces :
`.iterion/config-pilot/` (ignoré par Git).

- Tests UI : client HTTP existant avec fetch intercepté ; PATCH sparse et
  SHA successives, verrou pendant overwrite, conflit interchamps, droits
  réévalués, refus, réseau, champs visibles non éditables et bascule native/JSON.
- Build de production inspecté : le module JSON n'a aucun importeur statique ;
  ses quatre modules json-render restent dans un seul chunk dynamique
  (147 904 octets JS, 43 126 gzip). Ce chiffre inclut le catalogue et ses
  dépendances, pas un surcoût mesuré du premier affichage complet.
- `TestConfigEditorPilotHTTP` : vrais login/cookies, middleware, RBAC courant,
  projection, allow-list, conflit, lecture après écriture et audit. La session
  dont le rôle est retiré perd immédiatement l'accès.
- Chromium : deux pages éditent réellement via HTTP, conflit explicite,
  conservation des changements distincts et relecture après rechargement ;
  panne du module lazy avec repli et sauvegarde ; rendu natif sans chargement
  du module JSON puis bascule sans perdre le brouillon.
- Revue locale : les défauts sont reproduits avant correction ; les
  permissions réduites/élargies et leurs PATCH sont réattaqués séparément.

**Frontière de preuve :** l'authentification est celle d'un compte de test
par mot de passe, pas d'un IdP SSO externe. Les stores auth/partages sont en
mémoire ; la forge est un fichier temporaire avec compare-and-swap. Les
handlers et services sont ceux de production, mais ce bilan ne prétend ni
un commit GitHub, ni une preuve Mongo, ni une modification de veille en
production. Aucun run LLM n'est nécessaire. Revue du plan inter-familles
indisponible dans cette session.
