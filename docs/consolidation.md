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

3. **Licence.** MIT pour hardness. Le fork de mvdan/sh est sous BSD-3-Clause
   et garde sa licence, que le paquet npm embarque avec le module wasm.

4. **Démo.** Elle dépend de genai v0.50.0, une version publiée, au lieu d'un
   `replace` vers `../../genai`. Elle se construit donc sur un clone seul.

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
  reviennent à leur état d'avant et l'erreur est rendue. Depuis le protocole 2,
  la restauration écrit les fichiers dans un filesystem de transit, qui prend
  la place de l'ancien à `restore_commit` : plus de copie complète pour le
  retour arrière. Les variables du shell ne sont pas touchées. Une revue du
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
  `make check-types` compile un fichier d'usage contre elles. Le paquet n'est
  pas publié.
- **API Go** (revue faite, version non étiquetée). Le fork de mvdan/sh est
  maintenant dans le module : la directive `replace` ne s'appliquait pas à un
  programme qui importe hardness, qui aurait reçu le mvdan/sh d'origine. Ce
  qui est exporté reste tel quel.

## Phase 3 : qualité et outillage (faite)

- **Tests des commandes.** `commands/testdata/scripts.txt` liste 376 lignes de
  commande. Leur sortie et leur code de retour sont comparés à ceux de GNU
  coreutils, grep, sed et findutils, enregistrés dans `expected.json` pour que
  le test tourne sans eux. La comparaison a montré des sorties fausses
  (`head` et `tail` sur plusieurs fichiers ou sans fin de ligne, `dirname a/b/`,
  groupes de `sed`, `s///2`) et des options courantes absentes. Sont ajoutés :
  adresses et commandes `p`, `d`, `q`, `y` et blocs de `sed`, expressions
  POSIX basiques, `grep -w -x -o -h -H -A -B -C`, `cut -c -b`, `tr -s -c`,
  `uniq -u -i`, `head -c`, `tail -c` et `tail -n +N`.
- **Fuzzing.** Cinq fuzzers : opérations et chemins du VFS, arguments des
  commandes, requêtes JSON, scripts. Ils ont trouvé trois défauts, corrigés :
  une redirection comme `>&7` faisait paniquer l'interpréteur, un `trap ...
  EXIT` se redéclenchait à chaque script suivant, et `set -n` laissait une
  session qui n'exécutait plus rien.
- **Limites de mémoire.** Avant, `echo {1..20000000}`, une variable doublée en
  boucle ou une récursion faisaient tomber un processus natif avant le délai.
  Une valeur, une expansion d'accolades, un tableau et la profondeur d'appel
  ont maintenant chacun leur limite, et le script s'arrête avec une erreur. La
  limite de `sort` est réglable et s'applique à `tail`. Le module wasm a en
  plus un plafond global de 512 Mio : au-delà il plante et le worker repart
  avec les fichiers du dernier appel terminé.
- **Pile du module wasm.** TinyGo donne à chaque goroutine une pile fixe et
  ne détecte pas son débordement. Avec la taille par défaut, une fonction
  shell récursive plantait le module dès 5 niveaux. La pile passe à 2 Mo, ce
  que demandent les 64 niveaux permis. Remplacé le 13 décembre 2026 par
  le compilateur Go standard, voir la phase 4 : ses piles grandissent à la
  demande et un débordement arrête le module proprement.
- **Intégration continue.** `.github/workflows/ci.yml` lance le contrôle du
  fork, le lint, les tests Go avec `-race`, les tests Node, le budget de
  taille, les types, les tests Chromium et les fuzzers. Il n'a jamais tourné :
  le dépôt n'a pas de remote.
- **Lint.** `golangci-lint` ne signale plus rien. Les erreurs ignorées qui
  restent le sont explicitement, avec leur raison.
- **Dépendance à python3** dans le test du zip : remplacée par un lecteur de
  zip dans le test.
- **Fork de mvdan/sh.** `third_party/mvdan-sh.patch` porte les changements,
  12 fichiers, et `scripts/fork-mvdan.sh` vérifie que l'arbre est la version
  amont plus ce patch, le régénère, ou reconstruit l'arbre depuis une autre
  version amont.
- **Taille du module.** Budget de 2,7 Mo, 900 Ko compressé, vérifié par
  `make check-size`. Le module fait 2,5 Mo et 844 Ko.

Reste ouvert après cette phase :

- Un programme Go qui embarque le shell n'a pas de plafond global de mémoire,
  seulement les limites par valeur. Décidé le 12 décembre 2026 : le serveur
  MCP fait tourner le module wasm dans un runtime qui plafonne sa mémoire.
- Le nombre de fichiers et de répertoires n'était pas borné : fait en phase 4.

## Phase 4 : contrôle, sécurité et serveur MCP (faite)

- **Serveur MCP.** `mcp/` est un module Go à part, pour que wazero et le SDK
  MCP ne deviennent pas des dépendances de la bibliothèque. `wasmhost` fait
  tourner `hardness.wasm` sous wazero, une instance par session, avec un
  plafond de mémoire réglable. `server` expose les outils `exec` et
  `list_commands`, en stdio et en HTTP. Une session qui épuise sa mémoire
  repart avec ses fichiers, grâce à une copie tenue hors du module, et les
  autres sessions ne voient rien.
- **Configuration par le protocole.** L'opération `configure`, première
  requête d'un module, règle délai, limites et politique. Avant, un hôte qui
  ne parlait que le protocole, navigateur compris, n'avait que les défauts.
- **Politique.** Listes `allow` et `deny`, nombre de commandes par script,
  taille du script, textes refusés. `help` n'annonce que ce qui est permis.
  Limite de débit par session dans le serveur.
- **Limites de ressources.** Le nombre de fichiers est borné. Le pic de
  `restore` n'est plus un sujet côté serveur : chaque session a sa mémoire
  plafonnée.
- **Contenus hors du JSON** (protocole 2, 13 décembre 2026). En base64 dans
  un seul document JSON, les contenus prenaient environ 16 fois leur taille
  dans la mémoire du module : avec 256 Mio, une session qui écrivait plus de
  12 à 16 Mio en un appel perdait ce qu'elle venait d'écrire, et le
  navigateur plantait vers 50 Mio. Les contenus passent maintenant à côté du
  JSON, par morceaux de 1 Mio (`read_chunk`, `restore_begin`,
  `restore_write`, `restore_commit`). Un test écrit 48 Mio, provoque un
  plantage sous wazero et retrouve les fichiers ; un autre copie et restaure
  50 Mio dans Node.
- **Audit.** Le serveur écrit une ligne JSON par script : session, script,
  commandes avec arguments et refus, durée, code de retour.
- **Commandes distantes.** Jeton porteur et limite de débit par client en
  option, et la règle d'écriture d'une commande en tête de `remote/remote.go`.
- **Modèle de menace.** `docs/threat-model.md`.

Reste ouvert après cette phase :

- La confirmation d'une commande par un humain. La version de `leash`, une
  variable d'environnement que le script pose lui-même, ne protège de rien.
  La bonne version passe par l'élicitation MCP et reste à écrire.
- Le serveur HTTP a un jeton unique pour tous les clients et pas de TLS. Pour
  des utilisateurs qui ne doivent pas se voir, il faut un serveur par
  utilisateur ou un proxy qui authentifie.
- Le module `mcp/` dépend de la bibliothèque par un `replace`, comme la démo.
  `go install` ne peut pas le construire de toute façon : le binaire embarque
  `hardness.wasm`, que produit `make build`. Décidé le 12 décembre 2026 : il est
  distribué par des releases GitHub construites par goreleaser, binaires et
  image sur ghcr.io.
- Un appel coûte environ 100 ms sous wazero pour un script trivial, à mesurer
  et à réduire si cela gêne. Mesuré le 13 décembre 2026 avec 256 Mio de
  mémoire : `echo` 136 ms, `seq 1 160000 > f` 0,85 s, `seq | head` sur 1 Mio
  3,7 s, et environ 0,12 s par Mio pour la copie que l'hôte lit après un
  appel. Le ramasse-miettes de TinyGo, déjà en mode précis, est le premier
  suspect, sans preuve.

  Traité le 13 décembre 2026. Trois causes : des tubes sans tampon, qui
  changeaient de goroutine à chaque ligne écrite ; une pile de 2 Mo allouée
  et remise à zéro pour chaque goroutine, dont une par appel de fonction
  exportée ; et les vérifications d'annulation que wazero insère dans chaque
  boucle. Les tubes ont un tampon de 64 Kio, l'hôte réutilise ses tampons,
  et le module est compilé par Go et non plus par TinyGo : `echo` passe de
  48 ms à 0,5 ms sous wazero, et écrire 48 Mio de 25 s à 0,8 s. Le module
  grossit de 0,86 à 2,2 Mo compressé ; le calcul pur est environ 30 % plus
  lent. Les vérifications de wazero restent, pour pouvoir arrêter un module
  qui ne rend pas la main.
- **Imbrication sans limite.** Signalé aussi par la session lightness. Go sur
  WebAssembly fait de chaque appel Go un appel du moteur : dans Node,
  environ 900 parenthèses imbriquées dans `$(( ))` épuisaient la pile de V8.
  Le `RangeError` laissait le runtime Go au milieu d'une fonction sans
  marquer le module comme planté, et l'appel suivant échouait sur un
  « deadlock ». Corrigé le 13 décembre 2026 : le parseur refuse plus de 256
  niveaux d'imbrication, chaînes de `|` et de `&&` comprises, et
  `hardness.js` tient pour planté un module dont un appel lève quoi que ce
  soit. Les appels de fonctions shell et les tubes ne coûtent presque rien
  en pile, chaque goroutine repartant d'une pile neuve. Sous wazero, la
  pile n'est bornée que par les 64 Mio de Go. Dans la même passe, `cp -r`
  appelait `MkdirAll` à chaque niveau, ce qui coûtait 24 s pour 1000
  niveaux, au-delà du délai du script ; il prend maintenant 0,3 s, et
  `cp -r`, `find`, `ls -R` et `chmod -R` vérifient le délai à chaque
  répertoire.
- **Snapshot d'une arborescence très profonde.** Un snapshot liste chaque
  chemin en entier : un arbre de 10 000 niveaux, des chemins d'environ
  20 Ko, faisait planter le module faute de mémoire. Corrigé le 13 décembre
  2026 : comme Linux, `vfs.Memory` refuse un chemin de plus de 4095 octets et
  un nom de plus de 255, y compris pour un arbre déplacé par `mv`, et compte
  la longueur des chemins dans un quota de 16 Mio. Sans ce quota, 100 000
  chemins de 4 Ko prendraient encore 400 Mo. Le script qui dépasse reçoit
  l'erreur ; le snapshot ne peut plus échouer pour cette raison.
- **Valeurs évaluées en arithmétique.** `x='1+2'; echo $((x))` donnait 0, et
  bash 3. Corrigé le 13 décembre 2026 : la valeur est évaluée comme une
  expression, avec la même limite de 256 niveaux que le parseur, partagée
  entre l'expression et les valeurs qu'elle évalue ; `x='x+1'` arrête le
  script. Une valeur contenant `$` ou une backquote est refusée : bash
  exécute la substitution de commande qu'il trouve dans l'indice d'un
  tableau, une injection connue. Au passage, `a ? b : c` ne choisissait `b`
  que si `a` valait 1. La revue Conclave a relevé deux défauts de la
  première version, corrigés avant le commit : `v1='v0+v0'; v2='v1+v1'; ...`
  doublait le travail à chaque niveau, dans une seule commande que le délai
  n'interrompt pas (22 niveaux : 31 s pour un délai de 3 s), d'où un budget
  de 256 Kio de valeurs par expression ; et la limite de profondeur
  arrêtait `$((1+1+...))` dès 257 termes. Une chaîne plate est maintenant
  évaluée en boucle. `syntax.Walk` et l'imprimeur restent récursifs et V8
  cédait vers 16 000 opérateurs : le parseur compte un niveau par 16
  opérateurs, soit 4096 sans imbrication. Une seconde revue a relevé que le budget
  ne comptait pas les valeurs lues comme noms ou comme nombres, ni
  l'expansion d'un opérande comme `$x` : une valeur de 1 Mio lue 2000 fois
  prenait 1,6 s dans une seule commande. Toute valeur lue est maintenant
  comptée. La branche fausse d'un ternaire, `a ? b : c ? d : ...`,
  échappait aussi à la limite d'imbrication depuis la v0.3.2 ; elle compte
  un niveau. La troisième revue a relevé que le budget repartait de zéro à
  chaque `$((...))` : `echo $((x)) $((x)) ...` le multipliait dans une même
  commande. Il est maintenant remis à zéro par l'interpréteur à chaque
  commande, là où il vérifie le délai. Une valeur comme `1 2` est refusée au
  lieu d'être lue comme 1.
- **Code de sortie de `sed q`.** Trouvé par le fuzzer : `sed q1000` sortait
  avec 1000. Il garde l'octet de poids faible, 232, comme GNU sed.
- **Cache des tests MCP.** Les tests lisaient `web/hardness.wasm`, hors de
  leur module : Go gardait leur résultat après une reconstruction. Ils lisent
  maintenant la copie que `make build` place dans le module `mcp`.

- **Arithmétique compatible avec bash.** Corrigé le 13 décembre 2026 :
  `$(( $a * 2 ))` développe `$a` avant d'analyser l'expression, comme bash,
  et `a='1+2'` donne 5 au lieu de 0. Les bases (`0x10`, `010`, `2#101`,
  jusqu'à 64), `let "x=1+1"`, `(( $n = 4 ))`, la lecture, l'affectation et
  l'incrément d'un élément de tableau ou de tableau associatif, les indices
  négatifs, `[[ x -eq 3 ]]` et l'erreur de `[ abc -eq 0 ]`, qui renvoie 2,
  se comportent comme dans bash. Une erreur dans `$((...))` arrête le script
  avec 1 ; dans `((...))` et `let`, elle renvoie 1. Le texte développé est
  réanalysé sans `$` ni backquote : une valeur ne peut toujours pas lancer de
  commande. Un indice au-delà de la longueur maximale d'un tableau est
  refusé avant que le tableau grandisse. `shell/testdata/arithmetic.tsv`
  liste 74 scripts ; un test compare leur sortie et leur code de sortie à
  ceux de hardness, un autre à ceux de bash quand il est installé.
  `declare -i` reste refusé. La revue Conclave a relevé quatre défauts,
  corrigés avant le commit : `&&` et `||` évaluaient leur opérande droit, et
  `$(( n && total/n ))` arrêtait le script quand `n` valait 0 ; `a[-1]=9`
  et `a+=([-1]=9)` faisaient paniquer l'interpréteur ; une clé de tableau
  associatif écrite comme une expression, `m[1+1]`, était refusée, et
  `${m[1+1]}` paniquait déjà avant ; une erreur de profondeur laissait le
  compteur décalé d'un niveau. En corrigeant les indices, il est apparu que
  `a=([100000000]=x)` allouait le tableau entier avant toute vérification :
  l'indice est maintenant borné avant, comme dans `a[i]=x`.
- **Marge de pile mesurée après croissance.** La première exécution d'un
  script profond agrandit la pile Go du module, et les suivantes partent de
  plus haut dans la pile de V8 : 250 parenthèses passaient au premier essai
  et plantaient au deuxième avec la moitié de la pile par défaut. Les
  mesures exécutent maintenant chaque script trois fois. Une parenthèse et
  un indice comptent deux niveaux, une chaîne plate un niveau par 8
  opérateurs : aucune construction ne fait plus planter le module dans ces
  conditions, le parseur les refuse avant.

## Phase 5 : après la v1

- **Modules WASI comme commandes**, avec accès aux fichiers : fait. Le paquet
  `wasi` sert les appels WASI preview 1 depuis les fichiers du shell, en Go,
  une seule fois pour les deux hôtes. L'hôte exécute le module (V8 dans la
  page, wazero sous le serveur MCP) et lui renvoie chaque appel. Un
  interpréteur embarqué dans hardness.wasm a été écarté après mesure : 5 Mo de
  plus et 225 fois plus lent. L'entrée d'un module est lue avant son
  lancement, ce qui permet les pipelines de modules sans interblocage.
  Protocole passé en version 3.
- **awk, diff, xargs** et `date`, `nl`, `paste`, `comm`, `rev`, `du`, `stat`,
  `realpath` : faits, comparés à GNU.
- **Fichiers dans OPFS** : fait, autrement que prévu. Un `vfs.FileSystem`
  synchrone sur OPFS demanderait `SharedArrayBuffer`, donc une page isolée
  (COOP/COEP), car ouvrir un fichier ou lister un dossier y est asynchrone.
  Le worker écrit plutôt les changements de chaque appel dans OPFS avant de
  répondre (option `opfs`) : plus de copie dans la page, reprise après
  interruption ou plantage, index en deux emplacements alternés comme point
  de validation, verrou Web Lock contre deux onglets sur les mêmes fichiers.
- **Base en lecture seule** : faite en v0.6.0. `vfs.Layered` montre une base
  sous les fichiers de la session, avec copie à l'écriture, hors snapshots,
  changements et quotas. Elle vient d'archives tar (option `base`, politique
  MCP, requête `add_base`). C'est ce qui sert la bibliothèque standard de
  CPython.
- **Sortie en direct et annulation dans la page** : faites. `exec` prend
  `onOutput`, qui reçoit la sortie au fil de l'exécution par le nouvel
  import `output` (protocole passé en version 4), et `HardnessWorker.exec`
  prend un `AbortSignal`. Les appels passent un par un au worker, ce qui
  permet d'annuler un appel en attente sans toucher les autres. Le worker
  rend à la page les modules compilés et les archives décompressées, qu'un
  redémarrage réutilise.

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
