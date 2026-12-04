# Portail P0 approfondi — configuration et équipe permanente

Comparaison exécutée le 4 décembre 2026 pour [#4103](https://github.com/SocialGouv/iterion/issues/4103),
dans la [PR #4104](https://github.com/SocialGouv/iterion/pull/4104).
Le [banc](../../../studio/prototypes/portal/README.md) conserve le premier
parcours et ajoute `/?suite=rich&variant=native` ou `variant=json`.

## Décision proposée

**Réemployer le design system iterion dans les deux cas. Garder React pour
les pages produit stables ; expérimenter json-render comme format de
composition des pages propres aux bots.** Le second lot montre une valeur
plus précise que « formulaires plus riches » : une composition JSON peut être
modifiée à l’exécution sans changer le renderer ni ses composants.

| Surface | Résultat exécuté | Décision proposée |
|---|---|---|
| Configuration métier connue | Sections, champs conditionnels, erreurs interchamps, sauvegarde et conflit fonctionnent dans les deux voies. | Une composition React avec métadonnées de champs suffit ; json-render ne dispense pas de la validation métier. |
| Tableau standard de l’équipe | Indicateurs, filtre, tri, détail et actions fonctionnent dans les deux voies. | Conserver une page native si sa composition est stable. La bibliothèque n’apporte pas un moteur de suivi des agents. |
| Pages variables selon le bot | La spec JSON utilise les mêmes primitives pour les deux pages ; un panneau supplémentaire lié au coût de l’équipe s’ajoute à chaud depuis l’éditeur sans nouveau code. | json-render devient un candidat concret pour un catalogue de surfaces déclaratives, versionnées avec les bots. |
| Nouveau contrôle spécialisé | Non réalisé par ce lot. | Il faudra toujours implémenter et tester le composant puis l’inscrire au catalogue ; une spec ne crée pas cette capacité. |

L’architecture proposée sépare **état et commandes iterion**, **composants
Studio réutilisables**, puis **composition React ou JSON**. Le renderer est
une vue ; il ne possède ni l’exécution, ni les droits, ni les budgets.
Le catalogue ne devient pas un deuxième harness.

## Existant réellement réutilisé

`Input`, `Textarea`, `Select`, `Card`, `Button`, `Badge`, `Tabs` et les
primitives `Table/THead/Th/TBody/Tr/Td` sont importés du Studio. Le tableau
conserve sa caption et les en-têtes sémantiques. Le nouveau `RichField` est
un raccord commun, pas un formulaire riche préexistant que l’étude aurait
simplement monté.

Deux acquis à distinguer :

- [ADR-077](../../adr/077-declarative-per-bot-config-share-surface.md)
  déclare déjà les champs partageables dans le manifeste. Toutefois,
  `ConfigShare/index.tsx` et `buildPatch` restent spécialisés sur `feeds` et
  `editorial`. L’éditeur possède déjà brouillon et conflit optimiste, mais
  ce n’est pas un moteur universel de formulaires.
- `Table.tsx` est une composition JSX accessible, pas une grille apportant
  gratuitement tri, filtres et sélection. Ces comportements vivent dans le
  modèle commun du banc. `WizardForm` n’est pas utilisé dans ce lot riche.

## Comparaison exécutée

Un modèle de simulation commun conserve le brouillon, les paramètres de
vue, la sélection par ID, les révisions et le journal. Le renderer natif lit
ce modèle ; json-render y accède par son interface `StateStore`, sans copie
indépendante de l’état. Le changement de renderer conserve les données.

| Épreuve | Comportement commun vérifié |
|---|---|
| Quotidien → hebdomadaire → quotidien | Champ du jour conditionnel ; sa valeur masquée est conservée et enregistrée, pas supprimée implicitement. |
| Seuil supérieur au budget | Erreur rattachée au champ, sauvegarde indisponible ; le driver refuse aussi une commande invalide. |
| Échec de transmission | Brouillon conservé, nouvelle tentative possible. |
| Révision distante modifiée | Refus de sauvegarde sans écrasement du brouillon ; rechargement explicite de la version actuelle. |
| Tri / filtre / état vide | Identité des agents conservée, aucun agent correspondant distingué d’un chargement. |
| Mise à jour entre demande et confirmation | Action refusée par ID + révision ; jamais redirigée vers une autre ligne. |
| Droits révoqués pendant confirmation | Contrôle désactivé et commande directe refusée par le driver. |
| Approbation et pause | Confirmation explicite, état et colonne calculée actualisés ; rejeu refusé. |
| Mobile | Page sans débordement à 375 px ; table défilable horizontalement. |

La composition JSON emploie des primitives granulaires, pas des widgets
opaques « BotConfig » ou « TeamTable ». Elle exerce réellement les bindings,
conditions de visibilité, répétition des lignes et paramètres d’actions.
L’éditeur de spec est un instrument de comparaison, pas une interface de
configuration proposée aux utilisateurs finaux.

## Évolution observée après la première version fonctionnelle

Ajout d’une section **Diffusion du rapport** avec le champ **Style de synthèse**,
et d’une colonne calculée **Intervention humaine**. Un instantané avant
modification est conservé localement dans `.iterion/portal-p0/evolution-before/`.

| Zone | Modification nécessaire |
|---|---|
| Modèle et métadonnées communs | Groupe de champs, nouvelle valeur de configuration, libellé calculé par agent. |
| Composition native | Regroupement des champs en panneaux et ajout de la colonne. |
| Spec JSON | Mêmes nouveaux panneaux et colonne, avec les types déjà au catalogue. |
| Registry JSON et contrôles communs | **Aucune modification pour cette évolution.** |

Cela prouve la réutilisation du catalogue, **pas** un avantage mesuré de temps
de développement. La variante React profite elle aussi des métadonnées de
champs. Les deux compositions ont changé ; seule l’édition de présentation
depuis la spec a été démontrée sans reconstruction de l’application.

## Mesure et preuves

Versions conservées : `@json-render/core` et `@json-render/react` **0.23.2**,
Zod résolu **4.6.7**. `prototype:portal:measure --rich` construit les deux
assemblages séparément et contrôle leurs modules. Le natif n’embarque pas
json-render ; aucun des deux n’embarque assistant-ui ni le parcours simple.

La mesure finale donne **77 339 octets JS gzip pour le natif**,
**121 731 pour JSON**, soit **44 392 octets ≈ 43 Kio** de plus.
Le CSS commun vaut **17 739 octets gzip**. Les sorties finales reproductibles
se trouvent dans `.iterion/portal-p0/rich-measurements.json`.
Ce surcoût inclut aussi l’éditeur de spec et sa validation : ce n’est pas le
poids pur de la bibliothèque, ni une latence CPU ou réseau. Les lignes
non vides, parfois longues, ne servent pas à conclure sur l’effort.

`prototype:portal:check` exécute le typecheck, le lint et **30 tests** : les
16 du premier lot, 12 parcours riches navigateur et 2 tests de contrats
modèle/spec. Les captures des deux pages sont dans les résultats Playwright.
La revue locale a confronté ces preuves et leurs limites ; le résultat du
gate global est consigné séparément dans la PR.

Deux pièges de raccordement ont été reproduits puis corrigés : `repeat`
répète les enfants du conteneur (donc sur `Body`, pas `Row`) ; un `$item`
direct en paramètre d’action désigne un **chemin**, alors qu’une expression
de valeur est nécessaire pour capturer l’ID/révision de la ligne affichée.

La validation ajoutée au banc refuse types inconnus, références absentes
ou héritées, cycles, watchers et chaînages de commandes. Les graphes acycliques
avec références partagées restent admis. La revue a fait rougir deux cas :
référence `constructor`, puis liste `request → confirm` sur un clic. Les
correctifs ont été retestés. `catalog.validate` seul ne prouve pas ce contrat.

Une spec structurellement valide peut encore provoquer une erreur de rendu
(par exemple répéter une chaîne au lieu d’un tableau). json-render contient
déjà cette erreur au composant concerné : ce bloc disparaît, sans alerte
visible par défaut, mais le reste de la page et l’éditeur restent accessibles.
Le test répare la spec et retrouve le brouillon intact grâce à la récupération
native de la bibliothèque. Aucun second mécanisme de récupération n’a été ajouté.

## Limites et prochaine intégration utile

Le modèle est une **fixture**, pas le service config-share ni un moteur
d’équipes permanentes. Ses contrôles locaux ne prouvent pas la concurrence
distribuée, la persistance, une projection de champs confidentiels, un audit
RGAA complet ou une sécurité générale face à toute spec hostile. La révocation
testée porte uniquement sur le droit d’écriture simulé. Le brouillon survit
au remontage React, mais pas au rechargement du navigateur. Les compositions
éditées à la main ne sont pas persistées lors du changement de renderer/page.

La prochaine preuve utile est **une seule page propre à un bot**, avec un
catalogue restreint branché sur les vrais droits, révisions et commandes
iterion. Elle devra distinguer le schéma des valeurs de la composition UI,
versionner la spec et traiter les composants inconnus. La génération par
claw et l’exploitation réelle d’équipes permanentes restent des lots distincts.
La revue inter-familles du plan n’a pas été disponible dans cette session.
