# Client ACP v2 : première qualification Claude

Tranche [#4150](https://github.com/SocialGouv/iterion/issues/4150), sous
l'epic [#4149](https://github.com/SocialGouv/iterion/issues/4149).
Le [profil de parité](acp-parity-profile.md) reste le contrat d'admission.

## Ce qui est implémenté

[`pkg/backend/acp`](../pkg/backend/acp) fournit un client Go v2 et un banc de
qualification. Ce n'est pas encore un `delegate.Backend` enregistré : aucun
`backend: acp` n'est admis dans un workflow. Le pont `claude_code` est utilisé
comme comparateur, sans nouvelle capacité ajoutée à ce pont.

- JSON-RPC NDJSON bidirectionnel, corrélation des identités par valeur,
  réponses et notifications réduites dans l'ordre du fil, fermeture des
  appels pendants, refus de v1 et absence de retry implicite.
- `initialize`, `session/new`, `session/resume`, prompt texte,
  `session/set_config_option` pour les valeurs select annoncées,
  `session/cancel` et `session/close`.
- Réducteur pour messages/chunks, outils, snapshots d'activité, coût cumulé,
  configuration et fin de replay. Omission, null, remplacement et patches
  `_meta` restent distincts. Deux chunks de texte égaux sont deux chunks :
  le protocole n'offre pas d'identité de chunk permettant de les dédupliquer.
- Une soumission active par session. L'ack prouve l'insertion. `Wait` produit
  un `Candidate` après écho attribuable, activité puis arrêt, background
  explicitement vide et aucune réponse client obligatoire en attente.
  Le motif d'arrêt reste explicite, y compris erreur/refus/annulation.
- Un refus local avant envoi ou une erreur RPC corrélée de prompt libère la
  soumission et retourne `nil`, sans inventer un état idle. Une écriture
  partielle ou un ack perdu reste indéterminé. Les erreurs d'autres trames
  ne peuvent pas devenir la preuve de non-insertion de ce prompt.
- Si l’ack désigne un message déjà connu avant la soumission, `Prompt` et
  `Wait` retournent `ErrAlreadyInserted` avec l’identité conservée. La
  réservation est libérée sans fabriquer de résultat ni forcer idle. Sans
  historique permettant cette preuve, le client reste conservateur.
- `Candidate` n'est **pas** un `delegate.Result` de confiance : validation
  métier de la sortie, admission des outils, comptes et durabilité restent
  à brancher avant une route de production. Une sortie vide ou un arrêt
  autre que `end_turn` ne devient pas un résultat de workflow réussi.
- Le launcher de qualification exige chemin, cwd et environnement explicites,
  coupe son groupe de processus et ne publie pas stderr. `NewClient` accepte
  aussi un stream fourni par un futur launcher sandbox. Ce launcher host ne
  constitue pas une implémentation du confinement des nœuds.

La taille de frame par défaut est 16 MiB, configurable par `MaxFrameBytes`.
L'appelant persiste la clé d'idempotence **avant** `Prompt`. Une déconnexion
après envoi conserve un résultat indéterminé ; aucune relance automatique.
Le client ne possède pas encore d'outbox durable. La reprise utilise une
connexion fraîche pour cette session et exige le snapshot courant après le
replay, avant la réponse ; elle n'exporte aucun état interne du harness.

Les plans, terminaux, commandes, sous-agents et extensions non interprétés ne
sont pas annoncés comme des capacités client servies. Ils ne donnent aucune
permission ni preuve implicite de clôture. Un `background` inconnu reste
inconnu. Les demandes de permission sont annulées par défaut ; un handler
explicite est nécessaire pour les autoriser.

## Références de la mesure — 2026-12-06

| Composant | Version mesurée |
|---|---|
| ACP v2 Preview | `69b215b69a45d4fad91a767aefe0cd3cbda7b8bb`, schéma et SHA-256 du profil |
| Claude ACP | `@agentclientprotocol/claude-agent-acp` 0.115.0, commit `2c2c6008bfbb2f510e3d5fafb7b1ef0ca94ce243` |
| SDK officiel utilisé par l'adaptateur | `@anthropic-ai/claude-agent-sdk` 0.3.333 ; SDK ACP 2.12.0 |
| Harness des deux chemins | même exécutable Claude Code 2.1.282 |
| Comparateur | `pkg/backend/delegate/claudesdk`, à la base iterion `54bddb66e3` |
| Fournisseur | serveur Anthropic loopback scripté ; modèle principal déclaré `claude-sonnet-4-6` |
| Placement | processus Linux local, HOME et workspace temporaires, environnement autorisé explicitement, credentials factices |

Le vrai adaptateur et le vrai CLI exécutent le protocole et les outils.
Le fournisseur fournit des réponses imposées : cette preuve mesure le harness,
**pas** la qualité du raisonnement ni la route Anthropic réelle. Dépense modèle
réelle : **0 $**. Les montants renvoyés par les SDK sont des prix synthétiques
calculés à partir des usages factices, pas des factures.

Une tentative séparée de revue du plan par Claude a rencontré le quota
hebdomadaire de l'identité locale : résultat de revue absent, coût rapporté
0 $. Aucun essai de qualification du backend via un fournisseur distant réussi
n'est revendiqué. La revue distante du diff par Revi a ensuite abouti ;
elle ne remplace ni cette qualification ni la revue préalable du plan.

## Résultats observés et écarts

| Contrat / témoin | Mesure | Limite de la preuve |
|---|---|---|
| P01 / Q01 | Négociation réelle v2 ; refus v1 et capacités absentes en fixtures. | La v2 n'atteste aucune politique native. |
| P02 / Q02 | Ack distinct de l'arrêt ; faux idle, texte provisoire, background non vide/inconnu et permission pendante ne franchissent pas la barrière. | Travail de fond natif et sous-agents complexes non qualifiés sur Claude. |
| P03 | Les deux chemins restituent `acp-fixture-ok` du serveur imposé. | Texte seulement ; multimodal non mesuré. |
| P06 | Avec le mode ACP **explicitement sélectionné** `default`, `Write` déclenche une permission. Refus : fichier absent. Autorisation : contenu attendu. Le hook PreToolUse du SDK donne les mêmes effets. | Un seul outil natif ; ni exhaustivité, ni réécriture, ni secret matérialisé. |
| P06, configuration implicite | Le même `Write` en mode ACP implicite écrit avec **zéro demande de permission**. | Ce n'est pas un défaut de JSON-RPC : le mode du harness autorise l'effet avant que le client ait à répondre. |
| P09/P10 | Un prompt texte ACP produit **2 appels** : un Sonnet et un Haiku ; le chemin SDK one-shot produit **1 appel** Sonnet. | Inventaire et contrôle des appels auxiliaires à qualifier, [#4151](https://github.com/SocialGouv/iterion/issues/4151). |
| P10, détail de tour | L'idle ACP porte l'extension Draft `usage` : 10 input, 3 output, total 13. Le SDK rapporte 10/3 pour la réponse principale. | Le socle `usage_update.used` reste une occupation de contexte, pas des tokens facturés. Pas de rapprochement exhaustif. |
| P10, coût déclaré | ACP `usage_update.cost` : 0,0001 USD ; SDK one-shot : 0,000075 USD dans ce scénario. | Prix synthétiques ; ces nombres ne prouvent ni facture exacte, ni respect d'un plafond global. |
| P13 / Q03 | Fermeture, autre connexion, reprise avec replay et snapshot courant ; restitution du message conservé. | Même machine et stockage natif disponibles. Pas de runner remplacé, checkpoint portable ou permission pendante restaurée. |
| Q11 | API publique `Prompt`/`Wait` : même clé avant fermeture puis après lancement d’un nouveau processus adaptateur et replay → même ID, `ErrAlreadyInserted` immédiat et aucun appel modèle supplémentaire. Aucun retry automatique. | Même HOME, workspace et stockage natif ; rétention après oubli/éviction, déplacement de runner et exactly-once des outils non qualifiés. |

L'appel Haiku est expliqué par
[`session-titles.ts`](https://github.com/agentclientprotocol/claude-agent-acp/blob/2c2c6008bfbb2f510e3d5fafb7b1ef0ca94ce243/src/session-titles.ts) :
l'adaptateur demande une génération de titre, même avec
`CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`. Le
[choix du mode natif](https://github.com/agentclientprotocol/claude-agent-acp/blob/2c2c6008bfbb2f510e3d5fafb7b1ef0ca94ce243/src/session-mode.ts)
explique pourquoi un client qui sait refuser une demande ne bloque pas tous
les outils par sa seule présence.

L'adaptateur accepte des options via `_meta.claudeCode.options` : le banc
emploie notamment `tools`, `settingSources`, `strictMcpConfig`, `maxTurns` et
`maxBudgetUsd`. C'est une interface de cet adaptateur, **pas** du standard ACP.
Les hooks JavaScript passés au SDK officiel ne deviennent pas des callbacks
sérialisables sur JSON-RPC. Il faut qualifier le chemin dispatcher/MCP ou une
interception native dédiée pour P07, sans déduire cette capacité d'un README.

`Candidate.Usage` conserve le snapshot brut de session : le coût est cumulatif,
`used` est une occupation de contexte. Le témoin à deux tours mesure des coûts
0,25 puis 0,75 USD et une occupation 100 puis 80 ; additionner les deux coûts
compterait le premier tour deux fois. Le futur backend doit rapprocher les
cumuls avec un baseline durable dans une même devise et période de comptage,
traiter les remises à zéro comme telles et inclure les appels auxiliaires.
Une différence arithmétique seule ne prouve pas l’attribution par tour. Cette
comptabilité reste à qualifier dans [#4151](https://github.com/SocialGouv/iterion/issues/4151).

## Reproduire sans credentials

Depuis un worktree préparé avec devbox :

```sh
devbox run -- go test -mod=vendor -race ./pkg/backend/acp
```

La fixture JSONL est validée hors ligne contre le schéma officiel épinglé,
conservé avec sa licence Apache-2.0. Les témoins réseau contrôlent les ordres
réponse/notification, la fermeture immédiate, les IDs échappés, les permissions
et les annulations concurrentes ; une comparaison de chaînes seule ne prouve
pas ces garanties.

Pour le vrai adaptateur : préparer la version exacte ci-dessus dans un checkout
séparé, installer son lockfile avec `npm ci --ignore-scripts --no-audit --no-fund`,
puis `npm run build`, avec les outils Node de devbox. Cette compilation ne fait
pas partie de `task check` et n'installe rien globalement. Fournir les chemins
absolus des exécutables à la cible dédiée :

```sh
devbox run -- env \
  ITERION_ACP_CLAUDE_ADAPTER=/absolute/claude-agent-acp/dist/index.js \
  ITERION_ACP_CLAUDE_CLI=/absolute/claude \
  task test:clilive:acp
```

Les tests créent leur propre HOME, leur workspace et leur fournisseur local.
Aucun credential opérateur n'est transmis. Les deux chemins reçoivent le même
exécutable et le même modèle principal. La cible mesure les métadonnées et
compteurs nécessaires, sans journaliser les prompts, corps HTTP, environnements
ou transcripts complets. La preuve réelle est opt-in (`clilive`) ; CI reste
sur les fixtures gratuites, et le tag est compilable sans exécution.

## Revue et suite

Les premières attaques ont reproduit une réponse perdue à EOF, l'attribution
au tour courant d'un ancien texte, une permission enregistrée trop tard et des
réponses de configuration réappliquées hors ordre. Les tests de régression
attaquent ces classes : présence des identités, naissance contre mutation du
message, réponse réellement écrite, réponse consommée une fois et ordre du fil.
La revue inter-famille du plan n'a pas pu s'exécuter (quota) ; les rondes locales
par sous-agents sont consignées dans la PR, sans les présenter comme cette revue.

Journal de la boucle locale (estimation initiale 6 rondes, plafond 20) :

| Ronde | Attaque et preuve conservée |
|---|---|
| 1 | EOF après réponse, IDs, permission hors barrière, ancien texte et alias de coût ; témoins négatifs puis corrections de la classe. |
| 2 | Vérification des corrections ; configuration mal formée et réponse appliquée hors ordre reproduites. |
| 3 | Réduction des réponses dans le reader ; réponse dupliquée et zéro Go implicite des champs d'admission reproduits. Qualification réelle : oracles replay/coût à renforcer. |
| 4 | Réponses consommées une fois, admission par décodage valide et oracles renforcés ; mutations de perte replay/coût détectées. |
| 5 | Snapshot assistant identique après idle : sortie conservée. Précision des entiers JSON contrôlée ; `UseNumber` évite une fausse égalité au-delà de 2^53. |
| 6 | Vérification bornée du correctif de précision et des assertions documentaires finales. |
| 7 | Revi : rejet certain de prompt confondu avec issue indéterminée (Rbc424d, medium). Témoins rouges RPC, contexte annulé et frame trop grande ; correction de la propriété de soumission. |
| 8 | Réponse de permission non envoyée et erreur de callback contaminant un prompt déjà envoyé : deux témoins rouges indépendants ; classifications locales exclues de l’erreur partagée de connexion. Écriture partielle conservée comme indéterminée. |
| 9 | Vérification indépendante bornée des frontières de provenance, rejet corrélé, état running et ambiguïté : mutations détectées, aucun finding restant dans la portée. |
| 10 | Revi : clé rejouée sans nouveau tour laissant Wait suspendu (Ra83746, medium). Deux témoins rouges idle/running puis résultat typé déjà inséré ; API publique mesurée sur Claude avant et après remplacement du processus. Question sur le coût cumulatif exécutée sur deux tours et explicitée. |
| 11 | Contre-vérification bornée de l’issue déjà insérée, de la propriété de soumission et des assertions du banc réel ; verdict dans la PR. |

La prochaine tranche possède les outils via le dispatcher existant, vérifie
l'exclusion des voies natives concurrentes, puis relie validation de résultat,
interactions et comptabilité. Les garanties de reprise multi-runner et les
scénarios cloud restent à livrer avant de prétendre à la parité complète.
