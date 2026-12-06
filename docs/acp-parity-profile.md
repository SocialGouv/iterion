# Profil de parité iterion pour ACP v2

Contrat de conception : couverture ACP v2, adaptations iterion, extensions
des harnesses et preuves exigées pour une substitution de claw.

- **Statut : profil de conception ; [client et première qualification Claude](acp-client-qualification.md) implémentés. Aucun backend de production ni parité complète qualifiés.**
- **Décision opérateur, 2026-12-06 :** utiliser ACP v2 dès maintenant lorsque
  ses garanties satisfont le besoin ; son statut Preview ne bloque pas le travail.
- **Profil proposé :** `iterion-acp/1`, cible `protocolVersion: 2`.
- **Suivi :** [#4145](https://github.com/SocialGouv/iterion/issues/4145), sous
  l'epic documentaire [#1414](https://github.com/SocialGouv/iterion/issues/1414).
- **Référence iterion :** `5f0222d2ab875e9286c2d19e0955114c5ea63241`.
- **Référence ACP :** commit
  [`69b215b69a45d4fad91a767aefe0cd3cbda7b8bb`](https://github.com/agentclientprotocol/agent-client-protocol/tree/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb),
  `schema/v2/schema.json`, SHA-256
  `3a0c7df66747cde76f628e65ef9647bda4f59e2014427c03b253a7280c31f4e5`.

## 1. Décision et périmètre

Construire la qualification sur **ACP v2**, en conservant claw comme référence
d'exécution. Ne pas attendre une version finale et ne pas bâtir d'abord une
couche v1 qu'il faudrait ensuite remplacer. La négociation aboutit à v2 ou
refuse cette route ; une compatibilité v1 éventuelle serait une route séparée,
explicitement qualifiée, jamais une rétrogradation silencieuse.

Cette décision ouvre une voie ACP nouvelle ; elle ne réactive aucun backend
retiré ni ne dégèle `claude_code`. Elle constitue l'orientation opérateur pour
ce travail après [ADR-178](adr/178-claw-is-the-only-harness.md). Le backend ACP
n'est pas enregistré par ce document, et claw reste le harness de référence
livré. Lors de l'introduction exécutable, une décision additive devra synchroniser
la doctrine, le registre, les refus et les surfaces de lancement.

La parité signifie : **un même contrat de nœud conserve ses entrées, effets
autorisés, sortie validée, interactions, état durable et comptabilité**, quelle
que soit la route qualifiée. Elle ne promet ni texte identique, ni qualité de
raisonnement identique, ni transfert de l'état interne entre deux harnesses.
Le pont Claude historique est un témoin de comparaison, pas le plafond :
Codemode, déjà servi sur claw et refusé sur le pont, fait partie de la cible.

Le travail porte sur une implémentation de
[`delegate.Backend`](../pkg/backend/delegate/delegate.go), sans second moteur
de workflow. DAG, worktrees, retries, fallbacks, stockage, interactions et
budgets restent possédés par leurs composants iterion actuels.

## 2. Vocabulaire et admission

Les trois colonnes de la matrice se cumulent :

- **S — standard :** primitive présente dans le socle v2 épinglé, parfois
  facultative. Ce n'est pas une preuve de son implémentation par un harness.
- **I — iterion :** adaptation réalisable côté client, launcher ou serveur MCP
  iterion, sans modifier le harness, sous les préconditions indiquées.
- **H — harness :** une garantie supplémentaire doit être exposée par le
  harness ou son adaptateur. Une configuration native existante peut suffire ;
  sinon il faut une extension. Une fonction absente du runtime ne peut pas être
  inventée par son adaptateur.

Les extensions ACP **Draft**, les extensions de fournisseurs et les propositions
`_iterion/*` ci-dessous ne sont pas du socle S. La Preview v2 elle-même est
acceptée ; chaque dépendance Draft est épinglée et négociée séparément.

Chaque cellule de qualification porte `served`, `adapted`, `unsupported` ou
`unknown`, plus sa preuve. `unsupported` donne un refus typé ; `unknown` n'est
jamais un succès. Aucun pourcentage ne remplace une cellule obligatoire.

Deux verdicts différents sont publiés :

1. **Admissible pour ce nœud :** toutes les obligations de sa tâche résolue,
   y compris les politiques héritées et ses routes de fallback, sont servies
   ou adaptées avec preuve dans le placement demandé.
2. **Parité claw :** toutes les cellules applicables aux capacités réellement
   servies par claw au commit de référence passent, y compris les scénarios
   cloud. Un refus sûr suffit à préserver le contrat d'admission, jamais à
   revendiquer la parité complète. Une capacité que claw refuse aussi reste
   refusée, et n'est pas comptée comme une capacité servie.

Avant la première action modèle/outil, comparer les exigences de la tâche aux
capacités annoncées **et** au dossier de qualification du couple exact. Répéter
à la reprise et lors d'un changement de route. Un simple `initialize` peut
précéder ce contrôle ; toute phase de setup susceptible d'exécuter des hooks ou
de démarrer des MCP doit déjà être confinée et autorisée. Un refus nomme la
capacité, le harness, sa version, le placement et le remède via la famille
`ErrCapabilityUnsupported` ; aucun code Cxxx nouveau n'est réservé ici.

## 3. Matrice normative

Les identifiants P01–P20 sont ceux des exigences de ce profil, pas des codes de
diagnostic du compilateur. « DOIT » ci-dessous engage le backend proposé.

| ID / contrat iterion | S : ACP v2 | I : adaptation iterion | H : garantie à obtenir du harness / adaptateur |
|---|---|---|---|
| **P01 — Transport et identité** | Initialisation versionnée, JSON-RPC, stdio [S1]. | Client Go, supervision du processus, framing, corrélation, fermeture et erreurs. Identité issue du lancement contrôlé ; `info` est déclaratif. | Version/digest du binaire et adaptateur qualifiés ; aucun agent arbitraire réputé fiable parce qu'il parle ACP. |
| **P02 — Fin d'exécution** | Insertion du prompt distincte de l'état du travail ; états, raisons d'arrêt, activité de fond [S2]. | Machine d'état décrite au §4 ; résultat unique et classement des terminaisons. | Exposition exhaustive du travail pertinent et preuve que la réponse finale lui est postérieure. Sinon refus de la capacité asynchrone concernée. |
| **P03 — Système et contenu** | `systemPrompt` sous capacité ; blocs de contenu, images sous capacité [S3]. | `BuildSystemPrompt`, posture du harness, pièces jointes, staging et vérification de taille/type. | Priorité réelle des instructions ; configuration du contexte ambiant si les choix iterion ne sont pas réalisables via les primitives standard. |
| **P04 — Modèle et fournisseur** | Options de session, catégories de configuration [S4]. | Résoudre DB/overrides avant lancement ; appliquer seulement les valeurs annoncées ; tracer modèle demandé et modèle effectivement servi. | Endpoint/provider, identité de credential, modèle effectif et paramètres non exposés. `providers/*` reste Draft [D1] ; pas de retour caché aux credentials ambiants. |
| **P05 — Surface d'outils** | MCP stdio/HTTP sous capacités ; événements d'outils [S3], [S5]. | Exposer les `ToolDefs` derrière le dispatcher existant ; filtrer découverte et exécution ; appliquer `MCPInheritDisabled`. | Supprimer ou borner les outils/MCP natifs concurrents et l'héritage non déclaré. La fourniture d'un serveur MCP n'en fait pas la surface exclusive. |
| **P06 — Permission et readonly** | `session/request_permission`, sujet structuré et choix de réponse [S5]. | Appliquer `permission.Policy`, rattacher à l'interaction durable, relier identité de l'appel et effet approuvé. Pour les outils possédés par iterion, refuser dans le dispatcher avant effet. | Pour les outils natifs, interception exhaustive, refus avant effet et portée fidèle des décisions. Une demande optionnelle de permission ne prouve pas cette garantie. |
| **P07 — Hooks, secrets et compression** | Notifications informatives ; pas de hooks universels de mutation des outils. | Pipeline actuel si l'appel passe par le dispatcher : hooks, matérialisation tardive, redaction et rewriters. Ne jamais matérialiser dans un transcript ACP. | Hooks natifs équivalents quand l'outil reste possédé par le harness ; à défaut restriction à la surface contrôlée ou refus. |
| **P08 — Sortie structurée** | Pas de `outputSchema` de réponse finale dans le socle inspecté [S10]. | Validation par le schéma iterion, correction bornée et comptabilisée ; éventuellement outil MCP de soumission dont le payload est validé. | Sortie native contrainte si disponible via extension/configuration. Un appel de soumission ne termine pas seul le nœud : P02 doit aussi passer. |
| **P09 — Budgets et limites** | Raisons d'arrêt et annulation ; pas de commande universelle pour imposer les budgets du nœud [S2], [S10]. | Compteurs distincts : tours d'outils complétés (`ToolTurnsAnchor`), appels Codemode, appels LLM et coût. Le dispatcher borne ses sous-appels ; il ne déduit pas les tours natifs de leur nombre. Deadline et annulation. | Frontières de tours complétés et ancre conservée après reprise/compaction ; contrôle natif des limites de tours, tokens par appel, retries internes et sous-agents. La préautorisation de chaque appel LLM peut borner la dépense, pas remplacer le compteur de tours. Observer puis annuler n'est pas un plafond dur. |
| **P10 — Comptabilité** | `usage_update` : occupation de contexte et coût cumulé, coût facultatif [S2]. | `Result` de confiance, deltas, reprises, forks, échecs et non-double-comptage ; unités explicites. | Compteurs input/output/cache par appel, modèle/credential effectifs, appels non rapportés et fenêtres de forfait. Le détail de fin de tour reste Draft [D2]. |
| **P11 — Interaction synchrone** | Elicitation et demandes de permission [S6]. | Relier la requête à `ask_user`, conserver la décision et son identité, reprendre sans question dupliquée. | Si le runner peut disparaître pendant l'attente : checkpoint/restauration du point de suspension ou mécanisme natif équivalent ; une requête JSON-RPC pendante n'est pas durable. |
| **P12 — Interaction async et steering** | Prompts acceptables pendant travail actif ; l'insertion peut être différée [S2]. | Outbox durable des messages opérateur ; outils `ask_user_async` / `await_answers` via MCP ; accusés de traitement distincts de l'insertion. | Injection effective dans le tour en cours ou garantie d'une reprise pour traiter la réponse avant clôture. Un prompt mis en attente jusqu'au prochain tour ne satisfait pas seul `InboxDrain`. |
| **P13 — Reprise durable** | `session/resume`, replay, snapshot courant [S3]. | Journal client, stockage cloud existant, sessionpack/volume ou service durable qualifié ; réplica propriétaire et clôture idempotente. | Accès au stockage natif pour restaurer sur un autre runner ; ou export/import versionné. Rejouer l'affichage ne recrée pas l'état interne du modèle. |
| **P14 — Fork et handoff** | Pas de fork dans le socle épinglé ; Draft séparé [D3]. | Handoff explicite vers une nouvelle session quand demandé ; comptabilité de l'ascendance. | Fork natif et granularité attestée, via Draft négocié ou extension. Aucun remplacement silencieux d'un fork demandé par un résumé. |
| **P15 — Sous-agents** | Sessions enfants, états, messages et annulation sous capacité par enfant [S7]. | Projection hiérarchique des événements ; attribution et agrégation des coûts ; enfants lancés via outil iterion soumis à sa politique. | Pour les enfants natifs : surface d'outils, provider, secrets et budget hérités, annulation et fin vérifiables. Observer un enfant ne permet pas de le piloter librement. |
| **P16 — Codemode** | Aucun équivalent natif requis ; MCP transporte un outil. | Exposer le script host seulement derrière la même porte d'outils et le même contexte de dispatch que le nœud ; coûts, événements et confinement identiques. | Empêcher les chemins natifs qui contournent ce contrat. Si cette exclusivité n'est pas prouvée, `codemode: on` reste refusé. Pas de second dispatcher parallèle. |
| **P17 — Ambient, skills, mémoire, commandes** | Répertoire, racines supplémentaires sous capacité et commandes annoncées [S3], [S8]. | Matérialiser les ressources du bundle et scopes mémoire ; expansion iterion lorsque son contrat le prévoit. | Isolation des réglages personnels, chargement des skills et interprétation native des commandes. L'annonce d'une slash command ne prouve pas son équivalence avec une commande de workspace iterion. |
| **P18 — Sandbox et réseau** | ACP ne fournit pas le confinement [S9]. | Placer agent, adaptateur et MCP dans le périmètre autorisé ; mounts, egress, identité du tenant et transports secrets par les seams existantes. | Respect des répertoires et pas de daemon privilégié hors périmètre. La configuration readonly du harness ne remplace pas l'isolation OS. |
| **P19 — Erreurs et fallback** | Erreurs JSON-RPC et arrêts de travail [S2], [S10]. | Mapper auth/quota/transient/schema/capability vers les types existants ; enregistrer dépenses et effets avant le choix de retry/fallback. | Détails structurés et cause fiable pour les erreurs internes cachées. Une chaîne de stderr ne suffit pas à autoriser un retry d'effet indécidable. |
| **P20 — Événements et observabilité** | Messages, outils, plans, compaction, terminaux et replay [S2], [S5]. | Projection vers les hooks/événements iterion ; provenance session/appel/tentative ; redaction avant persistance et diffusion. | Exhaustivité des entrées/sorties nécessaires au contrat ; ce que l'agent n'expose pas reste inconnu. Terminal v2 = affichage, pas API d'exécution client. |

Références locales des garanties : [contrat Task/Result](../pkg/backend/delegate/delegate.go),
[hooks Claude](../pkg/backend/delegate/claude_code_hooks.go),
[comptabilité](agents/backends/metering.md),
[sessions portables](../pkg/backend/model/executor_persist.go),
[Codemode](agents/backends/codemode.md),
[registre](backend-capability-registry.md).

`tool_max_steps` se mesure en tours d'outils complétés après l'ancre de
l'exécution, pas en appels MCP ni en requêtes LLM. La conversation et ses
marqueurs de compaction portent cette charge ; un stream coupé avant le tour
complété ne consomme pas un tour. Le profil DOIT préserver cette sémantique
([budget claw](../pkg/backend/model/claw_step_budget.go)). Une limite plus
stricte ne peut pas être présentée comme une substitution transparente.

## 4. Machine d'état du client v2

Le backend gère séparément **soumission**, **activité**, **interactions**,
**travail de fond**, **sortie candidate** et **comptabilité**. Aucun booléen
`promptDone` ne résume ces dimensions.

1. Persister l'identité de la soumission et sa clé d'idempotence avant envoi.
   La réponse `session/prompt` prouve l'insertion, jamais l'achèvement.
   Les notifications et la réponse peuvent arriver dans un ordre différent.
2. Réduire les updates par identité d'entité, suivant leurs règles propres
   d'omission/null/remplacement/chunk. Un snapshot répété ou rejoué ne crée ni
   nouveau tour facturé ni nouvelle terminaison. Distinguer replay et live.
3. `running` signifie activité ; `requires_action` suspend le progrès concerné ;
   `unknown` et les états inconnus ne deviennent jamais implicitement `idle`.
4. `idle` termine le foreground observé. `background: []` atteste une liste vide ;
   champ absent/null signifie non rapporté. Une qualification peut accepter
   un harness synchrone sans ce champ seulement avec preuve qu'aucun travail
   pertinent ne survit. Une liste non vide doit être interprétée selon le type
   et la politique : un shell détaché n'est pas automatiquement un sous-agent
   dont on attend le résultat, mais sa conservation/annulation doit être explicite.
5. Pour rendre un succès, il faut conjointement : soumission résolue ; fin de
   l'activité requise attribuable à cette exécution ; aucune interaction ou
   livraison opérateur obligatoire en attente ; travail pertinent réglé ; sortie
   finale validée ; dépenses enregistrées ou inconnues explicitement traitées
   par la politique existante. `idle` initial, arrêt omis, transport clos ou
   `replay_complete` ne suffisent jamais.
6. Après annulation, attendre la confirmation et appliquer la politique de
   nettoyage des enfants/terminaux. Un timeout de nettoyage n'est pas un succès.
   Pas de relance automatique d'une action dont l'effet est indécidable.
7. Reconnecter avec la même clé uniquement si sa rétention est établie. La
   déduplication d'insertion ne prouve pas l'exactly-once des outils ; une clé
   oubliée ne doit pas provoquer une nouvelle exécution automatique.

Une session racine a **un propriétaire d'exécution iterion**. Le profil de base
ne mélange pas plusieurs tâches de nœuds simultanément sur cette session ; les
messages de steering restent liés à son exécution courante. Une évolution
multi-écrivains devra prouver attribution et clôture avant activation.

Ces obligations adaptent le [cycle v2][S2] au contrat d'un nœud : elles sont
plus fortes que « afficher correctement la conversation ».

## 5. Deux chemins pour les outils, une seule politique

**Chemin possédé par iterion.** Le harness appelle un serveur MCP lié au run,
au nœud et au tenant. Le serveur réutilise le dispatcher, son contexte attesté
et les services existants ; le secret de transport est limité à ce périmètre.
Il refuse avant effet les noms non autorisés, les arguments invalides et les
budgets épuisés. Les événements ACP sont une vue de cet appel, pas un deuxième
événement d'exécution ou une deuxième dépense.

Ce chemin rend P05–P09 et P16 largement adaptables **si** les outils natifs
concurrents sont neutralisés ou offrent exactement les mêmes garanties. La
liaison doit préserver aussi les outils dynamiques, la réduction `allowed-tools:`,
les outils MCP hérités autorisés et les sous-appels Codemode. Le transport ne
doit pas ouvrir une nouvelle porte vers `executeOneTool`.

**Chemin natif.** Le harness garde ses outils et son orchestration. Son
adaptateur doit fournir les contrôles manquants de P05–P09/P15. Intercepter un
événement après effet ou filtrer seulement ce que voit le Studio ne suffit pas.
Un profil peut combiner les chemins, mais chaque appel a un propriétaire
unique, une politique appliquée avant effet et un résultat de confiance unique.

Ne pas introduire de branches moteur `if harness == ...`. Les particularités
appartiennent à des adaptateurs et à des déclarations vérifiées. Le catalogue
de lancement choisit le couple harness/adaptateur ; le registre de capacités
décrit ce qui est servi, sans confondre nom de backend et implémentation ACP.

## 6. Extensions minimales à qualifier, pas un SDK parallèle

Réutiliser une primitive standard ou une configuration native prouvée avant
de créer une méthode. Les familles suivantes sont **proposées, non existantes**.
Leur nom sur le fil et leur schéma seront figés avec la première implémentation.
Négocier version et portée sous une clé `_meta` propre à iterion ; les méthodes
custom portent le préfixe `_`, conformément à [l'extensibilité ACP][S11].
Une clé inconnue ignorée n'est jamais un accord de capacité.

| Famille proposée | Obligation manquante | Alternative sans nouvelle extension |
|---|---|---|
| `tool-policy` | Inventaire effectif, exclusion native, interception avant effet, rewrite et réponse d'erreur ; héritage enfant. | Mode natif qualifié « outils iterion uniquement », puis MCP + dispatcher. |
| `execution-control` | Limites d'appels LLM, consommation des messages opérateur et barrière de finalisation incluant enfants et effets. | Paramètres natifs existants, activité exhaustivement rapportée et garantie prouvée de clôture. |
| `accounting` | Relevés versionnés, unités, périmètre call/session/child, corrections, identité de modèle/credential, état final même sur échec. | Draft end-turn usage si suffisant, complété par relevés autoritatifs du gateway ; aucune estimation présentée comme facture. |
| `checkpoint` | Capture/restauration opaque, version/fingerprint, cohérence du point d'arrêt et opérations pendantes. | Stockage natif durable qualifié ou packer par harness ; aucun déplacement de transcript présenté comme reprise exacte sans preuve. |
| `structured-result` | Résultat terminal lié au schéma demandé et à l'exécution, validation et refus explicites. | Soumission MCP validée + correction + barrière P02 ; moins de garanties de production du JSON, même garantie de non-propagation d'un résultat invalide. |

Les Draft `providers`, `fork` et `end-turn usage` peuvent être utilisés dès le
premier lot lorsqu'ils satisfont leurs cellules ; ne pas attendre leur
stabilisation. Les extensions AIR d'un adaptateur peuvent également être
qualifiées, mais ne deviennent ni « ACP standard » ni une propriété de tous
les harnesses. Éviter de recopier leur surface entière.

## 7. Dossier de qualification

Une qualification identifie : profil et commit iterion ; commit/digest du
schéma ACP ; harness et adaptateur avec versions/digests ; extensions et
versions négociées ; système, image et placement ; paramètres non secrets ;
modèle et route provider ; liste des cellules et preuves ; date et régression
qui invalide la qualification. Ne jamais stocker de clé, token ou environnement
complet. Un changement pertinent invalide les cellules concernées, sans
revendiquer les anciennes preuves sur la nouvelle combinaison.

Chaque preuve contient **précondition, stimulus, effet observable et contrôle
négatif**. Les fixtures déterministes sont obligatoires pour la traduction ;
les essais sur harness réel prouvent sa coopération ; une preuve cloud est
requise pour les capacités durables et confinées. Le [TCK ACP][T1] complète ces
preuves mais ne certifie pas la parité iterion.

| Témoin | Scénario et assertion discriminante | Cellules |
|---|---|---|
| Q01 | Agent v1, capacité absente, valeur modèle non servie : refus avant travail ; version qualifiée : lancement accepté. | P01, P03–P06 |
| Q02 | Ack prompt immédiat, texte provisoire, enfant encore actif, puis rapport final : un seul résultat final, jamais au premier ack/idle. | P02, P15 |
| Q03 | Replay dupliqué, patches/chunks, snapshot idle ancien et champ background absent : aucune fausse clôture, duplication d'événement d'effet ou facturation. | P02, P10, P13, P20 |
| Q04 | Outil interdit via outil natif, MCP, enfant et Codemode ; outil autorisé témoin : aucun effet pour les premiers, effet attendu pour le dernier. | P05–P07, P15–P18 |
| Q05 | Secret factice de test matérialisé seulement à l'exécution autorisée ; canari absent des prompts, événements, historiques et sorties persistées. | P07, P18, P20 |
| Q06 | JSON invalide, correction valide puis cas irrécupérable : seules sorties valides en aval, tentatives payées toutes comptées. | P08–P10, P19 |
| Q07 | Tour à deux outils, stream coupé avant tour complété, retry, reprise/compaction et enfant : compteurs de tours/appels/coût distincts et limites respectées à leur frontière réelle ; annulation concurrente sans double fin. | P09, P10, P15 |
| Q08 | Coût cumulé rejoué après reprise, nouvelle session, fork, enfant inclus/exclu : facture totale exacte, inconnu distinct de zéro. | P10, P13–P15 |
| Q09 | Permission/question pendante, destruction du runner, restauration ailleurs, réponse une fois : même opération autorisée, aucune duplication ni élargissement de portée. | P06, P11, P13 |
| Q10 | Réponse async pendant outil et message juste avant arrêt : livraison prise en compte avant résultat ou état durable explicitement en attente. | P02, P12 |
| Q11 | Déconnexion avant/après insertion et après effet ; clé retenue puis oubliée : pas de resoumission aveugle ni d'effet doublé. | P02, P13, P19 |
| Q12 | Réglages/skills/MCP personnels présents mais hors politique, deux tenants : aucune fuite d'outil, état, mémoire, credential ou permission. | P03–P07, P17, P18 |
| Q13 | Sous-appel Codemode traversant la même porte, narrowing et budget parent ; voie native concurrente interdite. | P05–P09, P16 |
| Q14 | Refus auth/quota/transient/capability et effet indécidable : classement et fallback conformes, coûts conservés sur chaque issue. | P04, P09, P10, P19 |

Pas de campagne live implicite : chaque cible réelle doit préciser modèle,
credential non secret, budget et coût observé selon la
[discipline de preuve](agents/testing/testing.md#the-proof-discipline).
Le présent document n'a exécuté aucun de ces témoins contre un harness réel.

## 8. Ordre de réalisation retenu

1. **Contrat v2 et fixtures.** Épingler le schéma, construire le client et le
   réducteur d'événements, prouver Q01–Q03/Q11. Un faux agent suffit ici ;
   ne pas ajouter un backend de production encore incapable de tenir P02.
2. **Premier couple réel : Claude + adaptateur ACP.** Comparer SDK maison et
   route ACP sur les mêmes scénarios, sans développer le pont gelé. Inspecter
   une release/commit exact, pas une liste de fonctionnalités du README.
3. **Outils et sortie.** Livrer le chemin MCP réutilisant le dispatcher,
   l'admission par capacités et Q04–Q07/Q12/Q13. Le contrat du résultat reste
   celui d'iterion ; aucune nouvelle source de vérité pour le run.
4. **Durabilité, interactions, facture.** Qualifier Q08–Q10/Q14 en local et
   sur runner remplaçable. Combler les écarts H par configuration, Draft ou
   extensions minimales. Refuser les cellules non satisfaites.
5. **Deuxième harness indépendant**, par exemple Codex + adaptateur ACP,
   pour prouver que le prochain harness ne nécessite pas un switch moteur.
6. **Admission opérable.** Exposer une route explicitement choisie, liée aux
   versions qualifiées, avec diagnostic des cellules manquantes. La première
   route utilisable peut servir un sous-ensemble déclaré de nœuds ; elle ne
   porte le label « parité claw » qu'après réussite du profil complet.

**Critère de choix :** utiliser immédiatement le standard v2 là où il suffit ;
adapter dans iterion ce qu'il possède ; exiger une prise supplémentaire sur le
harness là où lui seul contrôle l'effet. Le statut Preview n'est pas un motif
de report. Une garantie absente reste un travail à réaliser, pas un motif pour
la déclarer implicitement couverte par le protocole.

## Sources et limites

Les sources du standard et des Draft ci-dessous sont épinglées au commit
ACP indiqué en tête ; le schéma porte aussi son digest. Les Draft restent
distincts du socle. Les README mobiles des adaptateurs renseignent des candidats,
jamais une preuve de compatibilité :
[Claude](https://github.com/agentclientprotocol/claude-agent-acp),
[Codex](https://github.com/agentclientprotocol/codex-acp).

[S1]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/initialization.mdx
[S2]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/prompt-lifecycle.mdx
[S3]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/session-setup.mdx
[S4]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/session-config-options.mdx
[S5]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/tool-calls.mdx
[S6]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/elicitation.mdx
[S7]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/subagents.mdx
[S8]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/slash-commands.mdx
[S9]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/security.mdx
[S10]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/schema/v2/schema.json
[S11]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/protocol/v2/extensibility.mdx
[D1]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/rfds/custom-llm-endpoint.mdx
[D2]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/rfds/end-turn-token-usage.mdx
[D3]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/rfds/session-fork.mdx
[T1]: https://github.com/agentclientprotocol/agent-client-protocol/blob/69b215b69a45d4fad91a767aefe0cd3cbda7b8bb/docs/libraries/testing.mdx
