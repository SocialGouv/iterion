# Vigie — fil éditorial et vues satellites

Premier lot UX de [#4107](https://github.com/SocialGouv/iterion/issues/4107), après
le [pilote de configuration JSON](config-json-pilot.md). Le parcours connecté
`/config-editor?bot=feed-watch` ouvre **Améliorer avec Vigie** ; **Configuration
manuelle** conserve l'éditeur existant. `surface=json` reste le comparateur
technique antérieur, pas le parcours conversationnel.

## Le parcours livré

1. Décrire ce qui manque au résultat ; un agent propose une consigne complète.
2. Comparer à la consigne Git actuelle et ajuster la proposition.
3. Fournir un extrait représentatif : l'agent produit deux exemples sur cette
   même matière, avec les deux consignes. Aucune URL n'est consultée.
4. Approuver le brouillon exact qui a servi à l'aperçu. Le serveur reprend
   `ApplyEdit`, son allow-list, sa validation et son compare-and-swap SHA.
5. Lire le reçu de sauvegarde. La consigne sera lue par une prochaine exécution ;
   approuver ne publie aucune veille.

Les sources, la cadence, l'activité réduite et la configuration de référence
sont des satellites dépliables. L'édition manuelle reste disponible. Le même
`ShareEditor` possède baseline, brouillon et révision ; les cartes ne possèdent
pas une deuxième configuration.

**Portée de l'aperçu :** illustration éditoriale sur un texte fourni, pas un
rejeu de `feed-watch` sur sa file réelle. Ni collecte, ni déduplication, ni
validation des liens du digest réel, ni webhook, ni consommation de file. Le
modèle peut se tromper ; il faut lire la comparaison, pas déduire une garantie
sur le prochain digest. Les équipes d'agents permanents et les retours des
lecteurs sans `config_editor` restent hors de ce premier lot.

## Autorité, exécution et conservation

Le serveur embarque un workflow fixe, `editorial_assistant.bot`, exécuté par
le service `runview` et le publisher habituel (local/cloud). Pas de harness
parallèle ni d'appel fournisseur direct : Claw, `permission: deny` sans
allow-list, contexte ambiant et mémoire désactivés, aucun dépôt attaché.
Le workflow n'est pas résolu dans les tiers de bots éditables. L'identité
`config-editorial-assistant` utilise le financement/routage configuré pour
l'équipe et ce bot ; une clé limitée à `feed-watch` ne lui est pas attribuée
implicitement. Le backend reste Claw ; le modèle de repli explicite est
`anthropic/claude-opus-5-5`, sous les overrides du routage existant. Budget du workflow : 0,50 USD et trois
minutes par demande ; les quotas et suspensions du gate restent applicables.

La capacité `config_editor` autorise cette commande bornée sur un partage
éditable, sans ouvrir le lancement générique ni la console des runs. Les
lectures et approbations recontrôlent le rôle, l'équipe, le partage, ses champs
accordés et la provenance exacte du workflow. Le périmètre du partage
(dépôt, référence, fichier, catégorie, grants) est empreinté : le retargeter
ne transfère pas ses anciens échanges. Les résultats renvoyés sont une
projection typée, après lecture par `store.ObserveRun` et vérification de
provenance ; aucun log brut, credential ou erreur interne n'est exposé.

Les tours sont des runs existants, pas une nouvelle base de conversation.
Chaque tour garde demande, contexte, SHA et résultat ; le tour suivant reçoit
le dernier résultat explicitement référencé et le brouillon courant. La vue
charge les 50 derniers tours du compte sur ce partage ; les trois derniers
sont dépliés. L’API accepte `?limit=N` et `?limit=0` pour lever cette fenêtre. Les opérateurs autorisés
à lire les runs de l'équipe peuvent aussi les consulter. La politique de
rétention des runs s'applique ; ce n'est pas une archive illimitée. La source
embarquée doit correspondre exactement : une évolution du programme rend ses
anciens tours indisponibles dans ce fil, sans supprimer les runs de la console
opérateur. La compatibilité d’historique entre versions reste à traiter avant
une généralisation du parcours.

La lecture demande le workflow fixe de l’assistant à l’index cloud avant le
filtre compte/partage en mémoire ; elle ne charge pas les autres workflows de
l’équipe à chaque rafraîchissement. L’historique de ce workflow reste chargé
avant le filtre compte/partage et la limite de 50. Le store filesystem conserve
son scan de métadonnées existant : ce pilote ne garantit pas un coût constant sur une
installation locale contenant beaucoup de runs.

En local, la création du run conserve maintenant l’équipe, le propriétaire et
le BotID, comme en cloud. Une exécution inline en attente conserve aussi son
programme, ses overrides et son routage/financement à travers un redémarrage.

Les retries réseau d'une même demande réutilisent `SubmissionKey`, dérivée
côté serveur du programme, du compte, du partage/périmètre et du contenu.
L'approbation ne prend ni nouveau texte ni nouveau SHA du navigateur : elle
charge le brouillon d'un aperçu terminé. Deux approbations de la même base
ne peuvent écraser une révision concurrente. Après conflit ou réponse perdue,
l'interface conserve le brouillon pour comparaison et demande une relecture.

**Le journal d'audit n'est pas une transaction distribuée avec Git.** Son
`interaction_id` relie l'approbation au tour, mais une panne après le commit
peut précéder son enregistrement ; les deliveries expirent en cloud et sont
en mémoire en local. Une réponse perdue ne vaut donc ni échec certain ni reçu
idempotent. Aucun retry silencieux contre un nouveau SHA. La configuration
relue reste la vérité ; les identifiants de révision désignent des blobs Git.

## Ce que json-render apporte

Composition lazy de deux cartes enregistrées (`Comparison`, `Preview`), sur
les résultats structurés de l'agent. Le renderer ne reçoit ni commande libre,
ni spec exécutable générée par le modèle, ni token. Le fil, les droits,
l'invalidation de l'aperçu et l'approbation restent natifs. Le repli React
réutilise exactement les mêmes composants et le même brouillon. Le gain UX
vient du parcours et de la révélation progressive ; aucun gain de temps
utilisateur n'a encore été mesuré.

## Vérification

- `TestEditorialConversationHTTP` : vrais login/cookies, admission, compilation,
  store de runs sur disque, projection, retry, révisions et refus. Seuls le
  modèle/publisher et la forge sont des doubles déterministes.
- `TestEditorialLocalRunKeepsProvenance` et
  `TestQueuedInlineRunKeepsItsProgramAndPrincipalAcrossRebuild` : vrai moteur
  local sans LLM, reconstruction de la queue et lancement avec contexte système.
- `pnpm pilot:editorial:check` : Chromium, vrai Studio et routes HTTP, modèle et
  forge déterministes ; parcours complet et repli natif des cartes.
- `editorialThread.test.tsx` : API à cookies, parcours, satellites, reprise,
  approbation unique, aperçu invalidé, conflit et révocation.
- `configEditorJson.test.tsx` garde la couverture de l'éditeur antérieur.
- Revue du plan de même famille ; revue de plan inter-familles indisponible.
  La revue distante du code par Revi (Claude) complète la boucle locale.
  Les preuves supplémentaires et résiduels sont consignés dans la PR.

### Qualification avec un modèle réel

La proposition et l’aperçu ont aussi été exécutés via l’API de lancement
cloud, avec le programme embarqué, un override de modèle
`openai_compatible/scaleway/glm-5.3` et des textes fictifs. Le contrat de sortie
est exploitable ; l’aperçu restitue le brouillon à l’identique. Un premier
comparatif trop favorable à la proposition a conduit à demander explicitement
deux traitements fidèles, avec les mêmes réserves factuelles. L’aperçu suivant
les conserve et reconnaît un gain modeste sur cet exemple.

Cette preuve porte sur un cas synthétique et le harness réel. Les droits,
révisions et approbations sont éprouvés par les tests HTTP ; aucune
configuration réelle n’a été modifiée ni aucun digest publié pour qualifier
le modèle. Elle ne mesure pas un gain UX et ne valide pas tous les modèles.
