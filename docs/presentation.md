# hardness : un shell pour agents, dans l'onglet du navigateur

## Le problème

Un modèle de langage devient utile quand il peut agir : lire des fichiers, les
filtrer, les transformer, enchaîner des commandes. L'outil le plus général
pour cela est un shell, que tous les modèles savent déjà écrire.

Donner un vrai shell à un modèle pose deux problèmes. Il faut une machine pour
l'exécuter, donc un serveur, des conteneurs et leur coût par utilisateur. Et
il faut contenir ce que le modèle exécute, alors qu'il répète ce qu'il lit et
qu'un fichier ou une page web peut lui dicter une commande.

## L'idée

`hardness` est un shell écrit en Go, compilé en WebAssembly, qui tient dans un
fichier de 8 Mo (2,2 Mo compressé). Il s'exécute là où se trouve
l'utilisateur, dans l'onglet de son navigateur.

Il ne touche jamais la machine qui l'héberge :

- les fichiers vivent en mémoire, dans le module ;
- une commande est soit une fonction de l'interpréteur, soit une fonction Go
  compilée dans le module, soit une commande que la page a ajoutée. Tout le
  reste est refusé avec le code 127 ;
- le module n'a ni réseau, ni processus, ni accès au disque. Il n'importe que
  des horloges, des octets aléatoires et deux fonctions pour appeler la page.

Le modèle écrit donc du shell ordinaire, avec ses tubes, ses redirections, ses
variables, ses boucles et ses fonctions :

```sh
grep -v '^#' ventes.csv | cut -d, -f2 | sort | uniq -c | sort -rn | head -n 5
```

Ce script tourne dans la page. Aucun serveur ne le voit, et il ne peut rien
atteindre d'autre que les fichiers de la session.

## Ce que le shell sait faire

- **Le langage.** L'interpréteur est celui de `mvdan.cc/sh`, la bibliothèque
  derrière `shfmt`. Tubes, redirections, substitutions, `if`, `for`, `while`,
  `case`, fonctions, tableaux, `eval`, `source`, scripts lancés avec `sh`.
  Les tâches de fond (`&`) sont refusées avant l'exécution.
- **Les commandes.** Vingt-deux commandes réécrites en Go sur le système de
  fichiers en mémoire : `cat`, `ls`, `cp`, `mv`, `rm`, `mkdir`, `touch`,
  `chmod`, `find`, `grep`, `sed`, `sort`, `uniq`, `cut`, `tr`, `head`, `tail`,
  `wc`, `tee`, `seq`, `basename` et `dirname`. Leur sortie est
  comparée à celle des outils GNU sur 376 lignes de commande. Elles couvrent
  les options courantes, pas toutes.
- **Les limites.** Un script s'arrête à son délai (10 secondes par défaut)
  avec le code 124. La sortie, la taille des fichiers, leur nombre, la taille
  d'une variable et la profondeur d'appel sont bornés. Le module entier est
  plafonné à 512 Mio.
- **La politique.** La page choisit les commandes permises ou interdites, le
  nombre de commandes par script et le délai. Chaque résultat liste les
  commandes lancées et celles qui ont été refusées.

## Comment il s'intègre à une page

```
┌─────────────────────────── onglet du navigateur ───────────────────────────┐
│                                                                            │
│   page (interface, boucle du modèle)          Web Worker                   │
│   ┌────────────────────────────┐   messages   ┌─────────────────────────┐  │
│   │ HardnessWorker             │ ───────────► │ hardness.wasm           │  │
│   │  exec, readFile, writeFile │ ◄─────────── │  shell + fichiers       │  │
│   │  copie des fichiers        │  changements │  en mémoire             │  │
│   └─────────────┬──────────────┘              └─────────────────────────┘  │
│                 │                                                          │
│          IndexedDB (persistance)                                           │
└────────────────────────────────────────────────────────────────────────────┘
```

Le module tourne dans un Web Worker, donc un script long ne fige pas la page.
Quelques lignes suffisent :

```js
import { HardnessWorker } from "@bornholm/hardness/worker";
import { IndexedDBStore } from "@bornholm/hardness/stores";

const hardness = await HardnessWorker.start({
  store: new IndexedDBStore("mon-espace"),
  config: { timeout_ms: 30000, deny: ["rm"] },
});

await hardness.writeFile("notes.txt", "b\na\n");
const result = await hardness.exec("sort notes.txt | head -n 1");
// { stdout: "a\n", exit_code: 0, cwd: "/home/user", commands: [...], duration_ms: 3 }
```

Trois mécanismes rendent l'ensemble utilisable au quotidien :

- **La persistance.** Après chaque appel, le worker remet à la page la liste
  de ce qui a changé. La page l'écrit dans IndexedDB, et les fichiers sont là
  au rechargement.
- **L'interruption.** `interrupt()` tue le worker et en démarre un autre avec
  les fichiers tels que le dernier appel terminé les a laissés. Les écritures
  du script interrompu sont annulées.
- **La reprise après plantage.** Un script qui épuise la mémoire fait planter
  le module. Le worker repart seul, avec la même copie des fichiers, et
  l'appel fautif renvoie une erreur.

## La démo

La démo est une page statique, publiée sur GitHub Pages après chaque release,
et servie en local par `make demo`. Tout tourne dans le navigateur : le
shell, ses fichiers et les modules WebAssembly. Elle a quatre panneaux, un à
la fois sur un téléphone.

- **Terminal.** Un vrai terminal, dessiné par xterm.js, avec historique,
  complétion et Ctrl-C. Sur un écran tactile, la ligne se tape dans un champ
  sous le terminal, avec les touches qui manquent au clavier du téléphone.
- **Fichiers.** L'arborescence de la session, gardée dans IndexedDB entre
  deux visites. On lit un fichier, on le télécharge, on récupère un
  répertoire en archive zip.
- **Journal.** Chaque script et chaque appel de fichier, venu du terminal ou
  d'un agent : les commandes lancées, leur code de sortie, ce que la
  politique a refusé, et la politique en vigueur. Un bouton autorise une
  commande refusée.
- **Contrôle.** Ce que le terminal et les agents ont le droit de lancer,
  modifiable à chaud. Pour un agent, une commande peut être autorisée,
  interdite, ou soumise à confirmation : la page montre alors le script et
  attend l'accord de l'utilisateur.

Les agents passent par WebMCP, dans les navigateurs qui le proposent : la
page leur offre `shell_exec`, `read_file`, `write_file` et `list_dir`.
Python, numpy, pandas, jq et sqlite3 se téléchargent la première fois qu'un
script les lance. Voir [demo.md](demo.md).

## Ce que l'approche change

- **Pas d'infrastructure par utilisateur.** Le calcul et la mémoire sont ceux
  du navigateur. Le serveur ne garde ni session ni fichier.
- **Les données restent chez l'utilisateur.** Un fichier déposé dans la
  session n'est envoyé nulle part tant que le modèle ne le lit pas.
- **Le périmètre est lisible.** Ce qu'un script peut faire se résume aux
  commandes du module et à celles que la page a ajoutées. La liste tient en un
  appel à `help`.
- **Le même module tourne ailleurs.** Le serveur MCP `hardness-mcp` exécute le
  même fichier wasm côté serveur, une instance par session, pour les clients
  qui ne sont pas des navigateurs.

## Ses limites

- Les commandes couvrent les options courantes. `sed` n'a pas toutes ses
  commandes, et les motifs n'ont pas de références arrière.
- Il n'y a ni `python`, ni `git`, ni `curl`. Un outil absent doit être écrit en
  Go dans le module ou ajouté comme commande distante. Exécuter des programmes
  compilés à part en WebAssembly est prévu, pas encore fait.
- Une commande distante reçoit toute son entrée avant de démarrer et renvoie
  toute sa sortie à la fin. Il n'y a pas de flux.
- La page garde une seconde copie des fichiers. Cela convient pour quelques
  dizaines de mégaoctets, pas pour des gigaoctets.
- Deux onglets ouverts sur le même espace de stockage écrasent leurs fichiers
  l'un l'autre, et la conversation de la démo n'est pas sauvegardée.
- Le bac à sable ne protège pas ce que le modèle peut lire. Tout fichier de la
  session peut finir dans une réponse ou dans l'URL d'un `fetch`.

Le détail de ce qui est garanti et de ce qui ne l'est pas se trouve dans
[threat-model.md](threat-model.md).
