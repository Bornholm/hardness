# Plan de consolidation vers une première version

État au 12 décembre 2026. La phase 1 est faite sur la base du commit `16d510c`. Ce plan s'appuie sur trois revues
Conclave, une par commit, dont les rapports sont dans `docs/reviews/`. Chaque
constat repris ici a été vérifié dans le code actuel. Ceux que les commits
suivants avaient déjà corrigés sont listés à la fin.

## Décisions

Prises le 12 décembre 2026 :

1. **Périmètre de la v1.** La bibliothèque navigateur et le serveur MCP. Le
   serveur MCP passe de la phase 5 à la phase 4.
2. **Nom.** Le projet s'appelle `hardness`. Le renommage est fait : module
   `github.com/bornholm/hardness`, exports `hardness_call`, `hardness_alloc`
   et `hardness_free`, classes `Hardness` et `HardnessWorker`, fichiers
   `web/hardness*.js`, messages `hardness: ...`. La démo reprend les fichiers
   enregistrés sous les anciennes clés `leash2`. Les rapports de
   `docs/reviews/` gardent les anciens noms, ceux des commits relus.

Encore ouvertes :

3. **Licence.** Le dépôt n'a pas de fichier LICENSE. Le fork de mvdan/sh est
   sous BSD-3-Clause et garde sa licence.
4. **Démo.** Elle dépend de `../../genai` par un `replace` local, donc elle ne
   se construit pas sur un clone seul. Soit une version publiée de genai, soit
   la démo sort du dépôt.

## Phase 1 : défauts vérifiés (faite)

Chaque correction a un test de régression, sauf mention contraire.

### Perte de fichiers de l'utilisateur

- La démo n'efface plus le store quand le démarrage échoue. Elle affiche
  l'erreur et garde les fichiers, et seul le bouton reset les supprime. Le
  bouton fonctionne aussi après un démarrage raté.
- `restore` accepte un répertoire courant qui n'existe plus : le shell reste
  dans son répertoire de départ. Le worker redémarre donc après
  `mkdir gone && cd gone && rm -r ../gone`.
- `moveLegacyFiles` ne supprime l'ancienne clé qu'après une copie réussie.
  Sans test : la fonction vit dans le script de la page.

### Délai d'exécution

- `Run` vérifie l'échéance en sortie : un script qui l'a dépassée rend 124 et
  `timed_out`, quoi qu'il ait écrit. `seq 1 1000000000 | sort | tail -n 1`
  s'arrête en 12 secondes dans le module wasm, contre 22 avant, avec ce
  résultat.
- L'entrée et la sortie de chaque commande échouent dès que l'échéance est
  passée, donc une commande au milieu d'une longue lecture s'arrête.
- `wc`, `tr` et `uniq` lisent leur entrée en flux. `sort` garde la sienne en
  mémoire jusqu'à 64 Mio, en comptant 64 octets de surcoût par ligne, et
  n'écrit rien quand une lecture a échoué. La mémoire d'un script reste
  bornée par le délai plutôt que par une limite propre : c'est en phase 3.

### Cycle de vie du worker

- Un worker remplacé avant d'avoir démarré transmet l'attente au suivant :
  deux `interrupt()` rapprochés se résolvent tous les deux.
- Après `terminate()`, les appels échouent au lieu de rester en attente, y
  compris ceux qui attendaient le démarrage.
- Un `onChanges` qui lève n'empêche plus ni le règlement de l'appel ni
  l'écriture dans le store. L'erreur va dans la console.
- Les messages d'un worker remplacé sont ignorés. Sans test : il faudrait
  provoquer un message déjà en file au moment de l'interruption.
- `changesSince` est dans le `try` du worker. Sans test, même raison.

### Commandes de l'hôte et scripts

- Une commande de l'hôte ne peut plus porter le nom d'un builtin de
  l'interpréteur, ni apparaître deux fois dans une requête.
- `sh -c SCRIPT NOM ARG` donne `NOM` à `$0`.

### Fidélité des commandes

- `cp` et `mv` refusent plusieurs sources vers une cible qui n'est pas un
  répertoire.
- `grep -q` s'arrête à la première correspondance et rend 0.
- `sed` garde l'absence de saut de ligne final, avec ou sans `-i`, et
  n'écrit pas le fichier quand l'édition a échoué.
- `<(cmd)` est refusé avant l'exécution, comme `&`.
- La date d'un répertoire entre dans les changements quand on y crée, retire
  ou déplace une entrée. La racine reste à part.
- `vfs.Touch` utilise l'horloge du filesystem quand il en a une.
- `eachInput` ferme les fichiers et remonte l'erreur de `Stat`.

### Serveur de démo

- `/api/chat` et `/api/commands/` ne répondent qu'aux pages servies par ce
  serveur : l'en-tête `Host` doit désigner la machine ou un hôte donné par
  `-hosts`, et `Origin` doit être le même hôte. Un tunnel a besoin de
  `HOSTS=son-nom make demo`.
- L'erreur du fournisseur reste dans le journal du serveur.

### Constat retiré après vérification

- `web/zip.js` et les dates. J'avais repris ce constat comme confirmé, à tort.
  Le format zip stocke l'heure locale, et le code lit un instant avec des
  accesseurs locaux : c'est le comportement attendu.

### Reporté

- Le handler `remote` sans point d'accroche pour une authentification : c'est
  un `http.Handler`, qu'un middleware peut envelopper. La règle
  d'authentification se décide en phase 4 avec le serveur MCP.

## Phase 2 : contrat de la bibliothèque

- **Concurrence** (fait). `Session.Handle` prend un verrou : les requêtes de
  plusieurs goroutines passent l'une après l'autre. `Shell` reste réservé à
  un seul appelant et le dit. Une commande de l'hôte ne doit pas envoyer de
  requête à la session qui l'exécute, elle attendrait sa propre fin.
- **Sémantique de `restore`** (fait). Il remplace le filesystem : ce que le
  snapshot ne contient pas est retiré. Si le snapshot ne s'applique pas
  (quota dépassé, fichier là où il faut un répertoire), les fichiers
  reviennent à leur état d'avant et l'erreur est rendue. Le retour arrière
  passe par une copie complète, donc il double la mémoire le temps de
  l'opération. Les variables du shell ne sont pas touchées. Une revue du
  commit (`docs/reviews/2026-12-12-b809099.md`) a montré deux défauts,
  corrigés : un snapshot où `/tmp` ou le répertoire personnel est un fichier
  ne se restaurait pas, et un mode 000 revenait en 644 ou 755.
- **Protocole** (fait). Un seul numéro, `api.ProtocolVersion`, couvre les
  requêtes JSON et les fonctions du module. Le module l'expose par
  `hardness_version`, `Hardness.load` refuse un module d'une autre version, et
  la session refuse une requête d'une autre version. Une requête sans version
  est lue comme la version courante. `hardness_call` rend une erreur pour un
  pointeur qui ne vient pas de `hardness_alloc` ou une taille plus grande que
  le tampon.
- **API JavaScript** (fait, sauf la publication). `package.json` liste les
  exports, chacun avec ses déclarations TypeScript écrites à la main.
  `make check-types` compile un fichier d'usage contre elles. Le paquet reste
  `private` tant que la licence n'est pas choisie.
- **API Go** (revue faite, version non étiquetée). Le fork de mvdan/sh est
  maintenant dans le module : la directive `replace` ne s'appliquait pas à un
  programme qui importe hardness, qui aurait reçu le mvdan/sh d'origine. Ce
  qui est exporté reste tel quel. L'étiquette attend la licence.

## Phase 3 : qualité et outillage

- **Tests des commandes.** Elles ne sont testées qu'à travers des scripts.
  Ajouter des tables par commande et une comparaison avec les vraies coreutils
  sur les options prises en charge.
- **Fuzzing.** Chemins du VFS, analyse des options, requêtes JSON, scripts.
- **Intégration continue.** `go test -race` (passe aujourd'hui),
  `golangci-lint` (22 erreurs non vérifiées, surtout dans les tests),
  construction TinyGo, tests Node, tests Chromium.
- **Limites de mémoire.** La mémoire d'un script est bornée par son délai.
  Lui donner une limite propre, et rendre celle de `sort` réglable.
- **Dépendance à python3** dans le test du zip : la retirer.
- **Fork de mvdan/sh.** Le garder comme une série de patches sur une version
  amont nommée, avec un script qui les réapplique, pour pouvoir suivre l'amont.
  Le script doit aussi réécrire les chemins d'import, puisque le fork est un
  ensemble de paquets du module.
- **Taille du module.** Fixer un budget (2,4 Mo aujourd'hui, 815 Ko compressé)
  et le vérifier en CI.

## Phase 4 : contrôle, sécurité et serveur MCP

Le contrôle est la raison d'être du projet, et le prototype en a moins que
`leash`. Le serveur MCP vient dans la même phase, parce qu'il expose le shell
hors du navigateur et dépend de la politique.

- **Serveur MCP** en Go natif sur la même `Session` : un outil pour exécuter
  un script, un pour lister les commandes, des sessions isolées par client,
  les transports stdio et HTTP. Il suppose une `Session` sûre en usage
  concurrent (phase 2).

- **Politique.** Aujourd'hui une seule fonction `Allow` par nom. Reprendre de
  `leash` les limites sur le nombre de commandes et la profondeur, les motifs
  refusés, la confirmation, les limites de débit.
- **Limites de ressources.** Mémoire des commandes, taille des entrées, nombre
  de fichiers. Mesurer aussi le pic de `restore` avec plusieurs sessions dans
  un même processus : s'il gêne, valider le snapshot avant de l'appliquer
  (quota, conflits de chemins) au lieu de copier les fichiers.
- **Audit.** Les enregistrements de commandes existent mais ne sortent que dans
  le résultat d'un appel. Prévoir un journal exportable.
- **Commandes distantes.** Authentification, limite de débit, et une règle
  écrite sur ce qu'une commande peut faire des arguments d'un modèle.
- **Modèle de menace.** Un document qui dit ce que le sandbox garantit et ce
  qu'il ne garantit pas, en particulier `fetch` comme sortie de données.

## Phase 5 : après la v1

- **Modules WASI comme commandes**, avec accès aux fichiers.
- **`vfs.FileSystem` sur OPFS** pour un stockage synchrone dans le worker.

## Constats des revues déjà corrigés

Signalés sur les deux premiers commits, absents du code actuel.

- Un appel qui ne change que le répertoire courant ne mettait pas à jour la
  copie des fichiers : corrigé, avec un test.
- Snapshot et restore perdaient les modes et les dates : corrigé.
- La démo sérialisait tout l'espace de travail à chaque écriture : remplacé
  par les stores incrémentaux.
- Aucun test du paquet `api` : il en a maintenant.

## Constat écarté par le lead

- L'opération `changes` ne consomme pas le journal avant de répondre :
  `ChangedSince` ne supprime que les entrées déjà acquittées.
