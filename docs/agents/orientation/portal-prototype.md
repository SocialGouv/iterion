# Portail natif P0 — comparaison des composants

Étude exécutée le 4 décembre 2026 pour [#4103](https://github.com/SocialGouv/iterion/issues/4103),
suite à la [proposition d’epic](https://github.com/SocialGouv/iterion/issues/3135#issuecomment-7409558043).
Le [banc et ses commandes](../../../studio/prototypes/portal/README.md) sont
isolés du point d’entrée de production.

Ce bilan décrit le premier parcours simple (mesures au commit `a90501376`).
L’[approfondissement sur deux pages riches](portal-rich-surfaces.md) compare
ensuite la configuration d’un bot et le suivi d’une équipe permanente.

## Décision proposée

**Réemployer d’abord les composants Studio pour le premier portail.** Le
parcours choisi ne justifie pas une migration du chat ou des formulaires.
Cela ne condamne pas les bibliothèques : le banc mesure leur adaptation à
ce parcours, pas toute leur valeur sur des conversations plus complexes.

| Couche | Décision P0 | Motif et prochaine preuve utile |
|---|---|---|
| Markdown, fichiers, formulaires, validations simples | Réutiliser les composants iterion | Le parcours fonctionne avec les composants déjà maintenus ; aucune réécriture nécessaire. |
| Chat assistant-ui | Différer le remplacement ; adaptateur disponible | Compatible avec les messages iterion et le renderer Markdown existant. Pour justifier la migration, mesurer un besoin qui manque réellement : navigation de conversations, branches, outils intégrés, accessibilité/scroll sur longs échanges. |
| json-render | Réserver aux surfaces variables ; pas de remplacement global de WizardForm | Le catalogue et le binding fonctionnent, mais le formulaire simple demande plus de raccordement que WizardForm. Prochain cas pertinent : plusieurs pages/tableaux composés par un bot, avec les mêmes primitives de design et un contrat de commandes validées. |
| assistant-ui + json-render | Composition techniquement possible | Les deux bibliothèques s’assemblent ; elles ne résolvent pas la même couche et ne doivent pas être comparées comme deux harness. |

Les API de persistance, droits, adressage et commande du futur portail restent
à construire dans iterion. Ni le runtime UI d’assistant-ui ni le store de
formulaire de json-render ne deviennent l’autorité d’exécution.

## Parcours et méthode

Une personne sélectionne un fichier, demande une veille, reçoit deux morceaux
de narration, précise le public et l’angle, consulte puis approuve le rapport.
La même fixture d’événements `RunEvent` est transformée par la **vraie fonction
`messagesFromEvents`** et son resolver IR. Les formulaires partagent le même
`FormSpec`, et les actions atteignent le même driver de scénario.

| Assemblage | Conversation | Formulaire / approbation |
|---|---|---|
| native | `AssistantTextCard`, `NodeOutputCard`, `Textarea` | `WizardForm`, `Button` |
| assistant | `ExternalStoreRuntime`, primitives Thread/Message/Composer | Composants iterion |
| json | Composants iterion | Catalogue, registry, StateProvider, actions et Renderer json-render ; contrôles iterion |
| combined | assistant-ui | json-render |

Le même `AttachmentFieldInput` est monté dans les quatre variantes, avec un
vrai `File` local. Aucun upload serveur n’est prétendu : le scénario ne lit
pas le contenu du document et produit une synthèse fixe, signalée dans l’UI.
Ce n’est ni le dock Studio complet, ni une migration de ses garanties de
resume, ni un moteur d’agents additionnel.

## Mesures reproductibles

Versions épinglées : `@assistant-ui/react 0.15.38`,
`@json-render/core` et `@json-render/react 0.23.2`, `zod 4.6.7`.
React du workspace : 19.2.8 ; Vite du lockfile : 8.2.4.

Quatre builds de production séparés, même code commun et mêmes styles. Somme
des fichiers JavaScript, chacun compressé en gzip niveau 9 ; tous les chunks
émis sont comptés. Le script contrôle par l’inventaire des modules que les
bibliothèques exclues ne se glissent pas dans la variante native.

| Assemblage | JS gzip, octets | Surcoût JS vs native | CSS gzip, octets |
|---|---:|---:|---:|
| native | 208 569 | — | 17 347 |
| assistant | 315 076 | 106 507 ≈ 104 Kio | 17 347 |
| json | 241 084 | 32 515 ≈ 32 Kio | 17 347 |
| combined | 348 058 | 139 489 ≈ 136 Kio | 17 347 |

Les noms de chunks peuvent faire varier quelques octets compressés après un
changement du banc. Ces chiffres ne mesurent **ni le premier chargement réseau,
ni une latence CPU, ni l’incrément d’une intégration dans le bundle Studio
complet**. Le CSS volontairement commun inclut les sources Studio.

L’adaptation contient 24 lignes non vides pour le chat natif, 39 pour le chat
assistant-ui, 8 pour la surface native et 65 pour json-render à cette mesure.
Ce décompte inclut les commentaires, exclut le banc commun et n’est **pas une
mesure de temps de développement**. Le gain de json-render serait dans la
réutilisation du catalogue sur de nombreuses surfaces, pas sur ces deux champs.

## Observations fonctionnelles

- Les quatre assemblages rendent la narration progressive et le rapport,
  transmettent les paramètres et acceptent l’approbation.
- Une mission refusée conserve son texte dans les quatre assemblages et
  peut être renvoyée. L’adaptateur assistant-ui doit signaler ce refus avec
  `MessageNotSentError` : résoudre `onNew` sans acceptation effaçait à tort
  le brouillon. Le test a échoué avant ce correctif et passe après.
- Un échec injecté **avant acceptation** des paramètres conserve les valeurs
  saisies et permet une nouvelle tentative. La coupure avant approbation
  laisse la décision en attente.
- Après remontage, le transcript accepté demeure car le driver commun reste
  en mémoire. Les brouillons de formulaire disparaissent dans les deux
  implémentations : la persistance des brouillons est une responsabilité à
  prévoir, pas un acquis gratuit d’une bibliothèque.
- WizardForm désactive la soumission invalide. Le renderer json-render du
  banc laisse soumettre, puis le driver la refuse : les contrôles de validité
  UX restent à câbler. La validation du catalogue porte la structure de
  l’interface, pas les règles métier des réponses.
- Une approbation rejouée est refusée par le driver après la première ; cela
  teste le raccordement des actions, **pas** une idempotence distribuée ni une
  panne après effet externe.
- Les seize parcours Chromium couvrent le scénario, la perte de brouillon,
  le retry, l’action obsolète, une soumission au clavier et l’absence de
  débordement à 375 px. Ils ne constituent pas un audit complet RGAA/WCAG.
- Aucun appel réseau distant observé pendant les quatre parcours complets.
  Le package assistant-cloud figure dans les dépendances transitives ; cela
  n’impose pas d’utiliser le service. Les tests qualifient ce banc sans SaaS.
- Un build Studio de production inspecté séparément (334 sourcemaps,
  3 659 entrées source) ne contient ni le prototype ni les deux bibliothèques.
  Le lockfile ajoute 55 paquets, sans modifier les définitions antérieures.
  Leurs manifests déclarent 52 licences MIT, 2 Apache-2.0 et 1 BSD-3-Clause.

## Ce qui reste à prouver

Transport réel Go, upload et téléchargement, authentification et périmètres,
transcript multi-appareils, notifications, reprise après crash, refus après
révocation, conservation des budgets et rotation des runs. Aucune de ces
garanties ne peut être déduite d’un remontage React.

Le test json-render utilise une spec construite par le code. La génération
par claw, les specs partielles ou adversariales et les actions de pages
externes nécessiteront leur propre preuve avant de devenir une surface produit.

## Revue et garde-fous du banc

La revue amont de même famille GPT a conduit à séparer les deux axes,
réemployer des composants purs plutôt que prétendre monter tout Studio,
signaler la sélection locale du fichier, et ajouter des commandes propres au
prototype : le typecheck et les tests unitaires standard ciblent `src` ;
le lint découvre les deux configs et chacune fixe sa racine explicitement.
Le test des brouillons est distinct de celui du transcript. Les recommandations
ont été adoptées ; pas de remplacement silencieux d’une preuve serveur par UI.
La revue croisée entre familles prescrite par le dépôt n’était pas disponible
dans les outils de cette session ; le plan reste explicitement non qualifié
sur cet axe.

Défauts du banc corrigés pendant l’exécution : enfants vides requis par la
validation du catalogue json-render, styles Tailwind des composants hors de
la racine Vite à inclure explicitement, lint des scripts `.mjs`, signalement
du refus dans l’adaptateur assistant-ui, racines explicites du parser ESLint
pour éviter l’ambiguïté entre les deux configs. Ces constats
décrivent le raccordement, pas des défauts démontrés des bibliothèques.

Les résultats bruts sont reproductibles avec `prototype:portal:check` et
`prototype:portal:measure` ; leur sortie vit dans `.iterion/portal-p0/`.
Le gate global du dépôt et la revue de livraison ont leurs résultats dans
le ticket #4103 / la PR, séparément des mesures de ce banc.

## Sources primaires

- [assistant-ui ExternalStoreRuntime](https://www.assistant-ui.com/docs/runtimes/custom/external-store),
  [licence et cloud optionnel](https://www.assistant-ui.com/pricing).
- [json-render](https://github.com/vercel-labs/json-render),
  [catalogue et registry](https://json-render.dev/docs/quick-start).
- Types, contrats et implémentations des versions installées, conservées
  dans `pnpm-lock.yaml` ; composants iterion importés directement depuis `src`.
