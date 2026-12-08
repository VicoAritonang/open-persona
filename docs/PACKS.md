# Persona packs: the file format and evaluation

A trained persona ships as one file, `fina.persona`: copy it, attach it to a release, bake it into an image, or download it from a server that holds it (`GET /v1/personas/{id}/pack`, `Client.Download`). The runtime is always the same: `persona.Open` (or `local.Open`) serves the file read-only.

## The `.persona` file

A pack is one SQLite file (pure Go, no cgo needed to read it) holding the frozen knowledge graph.

| Property | Value |
|---|---|
| Extension | `.persona` (`persona.PackExt`) |
| SQLite `application_id` | `0x4F504E50` ("OPNP", `persona.PackApplicationID`) |
| SQLite `user_version` | pack format, currently `1` (`persona.PackFormat`) |
| Journal | none: compacted with `VACUUM`, `journal_mode=DELETE`, marked frozen |

The header lets a file identify itself before it is read as a graph. `persona.Open` refuses a file with another application ID (a memory database, say), and refuses a format newer than the build understands rather than misreading it. Packs written before the stamp existed (application ID 0) still open, as format 0.

What the file contains:

| Table / meta key | Content |
|---|---|
| `nodes` | `core` (identity block), knowledge units (`principle`, `rule`, `procedure`, `concept`, `reference`, `example`), `source` (verbatim training chunks), `entity` (tags and cited provisions) |
| node `meta` | a unit's metadata (`UnitMeta` as JSON); a source chunk's record: its content ID, its document, the document's metadata, and what was extracted from it |
| node `valid_at`, `invalid_at` | a unit's `valid_from` and end of validity, mirrored in the graph's own bitemporal columns |
| `edges` | unit → source (`source`), unit → tag (`mentions`), unit → provision (`cites`), provision → provision (`replaced_by`, or any relation given in training) |
| `nodes_fts` | BM25 index (contentless) |
| `vectors` | embeddings, when trained with an embedding model |
| meta `spec` | the persona spec, including `id` and `version` |
| meta `report`, `eval` | training report; held-out evaluation results |
| meta `trained_at`, `train_model`, `embed_model`, `embed_text` | provenance |
| meta `knowledge_as_of`, `changelog` | the date the material is current as of; the builds this pack descends from |
| meta `core_input`, `validity` | hash of the identity core's input (an update reuses an unchanged core); whether any node carries dates |

None of this changed the pack format: packs written before metadata existed open as they always did, every unit valid at all times.

**The pack contains the training material verbatim** (the `source` nodes), so anyone holding the file can read it. Treat a pack as being as confidential as the documents it was trained on.

### Identity and versions

`spec.json` carries `id` (lowercase letters, digits, hyphens; derived from `name` if missing) and `version` (semantic versioning, default `0.1.0`). A version is immutable: retraining on changed material means a new version. Training is not byte-reproducible (LLM extraction, timestamps), so never ship different bytes under an existing version; a registry such as the hosted platform's rejects them.

### Retrieval policy: the spec's `retrieve`

The spec carries the pack's retrieval defaults. They travel inside the pack, so changing them means a new pack version, not new code; `RetrieveOptions` passed at runtime still win.

```json
"retrieve": {
  "units": 12,
  "sources": -1,
  "pool": 3,
  "rules": [
    {"name": "old code", "match": "(?i)\\(KUHP lama\\)", "except": "(?i)padanan", "unless_query": "(?i)\\blama\\b|sebelum 2026", "factor": 0.4},
    {"name": "repeal notes", "match": "(?i)dicabut", "if_query": "(?i)masih berlaku", "factor": 2}
  ]
}
```

| Field | Meaning |
|---|---|
| `units` | knowledge units per prompt (runtime default 8) |
| `sources` | verbatim excerpts per prompt (runtime default 2; `-1` for none) |
| `rules` | rank rules, below |
| `pool` | with rules set, every channel fetches `pool` × the budget (default 3) so a rule can promote an item from below the cut |

A **rank rule** multiplies the fused score of the items it matches. `match` and `except` are Go regular expressions tested against an item's title and the first 400 characters of its body; `if_query` and `unless_query` against the query. `factor` must be above 0: below 1 demotes, above 1 promotes. A pack that mixes current and outdated material (a statute and the law it replaced, this year's price list and last year's) uses rules to rank the current material first without deleting the rest, and `unless_query` lets a user who asks about the old material still get it first.

With rules active, retrieval also drops near-duplicates: an item whose title, or whose opening text, repeats a higher-ranked item's. `RetrieveOptions.NoRules` turns the rules off for one call (to compare rankings, say). Rules are validated when the pack is trained and again when it is opened: a pattern that does not compile, an empty `match`, or a factor of 0 or less is an error.

More retrieval policy, all of it data in the spec:

| Field | Meaning |
|---|---|
| `validity` | what retrieval does with knowledge not in force at the query's date: `demote` (default), `filter`, `off` (see below) |
| `demote` | the score factor for `demote` (default 0.25) |
| `synonyms` | `[{"match": "(?i)\\bKPR\\b\|dilelang", "add": "hak tanggungan"}]`: when the query matches, the terms are added to the lexical search (not the vector search, which already matches by meaning). Bridges everyday words and terms of art without retraining |
| `siblings` | how many related units to add after the top ones: units from the same source passage first, then units citing neighbouring articles (±5) of the same document. A case that needs several elements of one statute (articles 44, 45 and 49) gets them in one call |
| `labels` | the words of the status markers (below): `in_force_from`, `not_in_force_since`, `replaced_by`, `note` |

A rank rule can also match **metadata** instead of text: `{"meta_match": {"status": "^dicabut$"}, "factor": 0.3}`. Fields: `status`, `kind`, `citation`, `doc`, `replaced_by`, `validity` (`in_force`, `not_yet`, `no_longer` at the query's date) and any key of `extra`. A rule needs `match`, `meta_match` or both.

## Knowledge that changes

Law, prices and policies change. A pack keeps the old and the new, knows which applies when, and can be rebuilt from changed material without paying for the unchanged part.

### Unit metadata and validity

Every unit can carry metadata (`persona.UnitMeta`):

```json
{"citations": [{"doc": "UU 1/2023", "article": "492", "label": "Pasal 492 UU 1/2023"}],
 "status": "berlaku", "valid_from": "2026-01-02", "valid_until": null,
 "replaces": [{"doc": "KUHP", "article": "378"}], "replaced_by": [], "extra": {"bab": "XXVII"}}
```

It comes from three places, later ones winning: the **source document's front matter** (below), the **extraction model** (a unit may carry a `meta` object; ask for it with `Trainer.Instructions`), and the domain's **`Trainer.Annotate`** hook, which sees every unit with its source and may fill in or correct anything, deterministically or with a cheap model. `status` is the domain's own word; validity is decided by the dates (`valid_until` is exclusive).

At runtime, `RetrieveOptions.AsOf` (default: now; `as_of` over HTTP, gRPC and MCP) is the date validity is judged at:

- `demote` (default): units not in force at that date have their score multiplied by `demote`. They stay reachable: a question about the old law still finds it. A unit that cites a provision the query names is not demoted, since the user asked about it.
- `filter`: units not in force are dropped.
- `off`: dates are ignored.

The knowledge text marks a unit's status after its kind, so the answering model sees it:

```
[rule][dicabut; tidak berlaku sejak 2026-01-02; pengganti: Pasal 415 UU 1/2023] Persetubuhan terhadap anak
```

with a closing note when any unit is not in force. The API returns the same as fields of every item: `status`, `citations`, `valid_from`, `valid_until`, `replaced_by`.

### Front matter

A source document can state its own status, once, for every unit extracted from it (`persona.ParseSource`; the CLI reads it from every `.md`/`.txt` file):

```markdown
---
doc: UU 8/1981
status: dicabut
valid_until: 2026-01-02
replaced_by: UU 20/2025
---
# Kitab Undang-Undang Hukum Acara Pidana
```

`doc` (or `citation`) names what the document is; `replaced_by` and `replaces` take citations (several separated by `;`); any other key goes to `extra`. When a statute is repealed, change its front matter and update the pack: **the front matter is not part of a chunk's identity, so nothing is extracted again.** The training report counts units per status.

### Citations and replacements

Spec `citations` patterns (or a Go `Trainer.Citations` parser) find references to provisions in every unit and in every query:

```json
"citations": [{"pattern": "(?i)pasal\\s+(?P<article>\\d+[a-z]?)\\s+(?P<doc>KUHP|UU\\s+\\d+/\\d{4})", "label": "Pasal {article} {doc}",
               "aliases": {"kitab undang-undang hukum pidana": "KUHP"}}]
```

Each provision becomes one node (key `uu-1-2023:492`), linked from the units that cite it (`cites`). Relations between provisions come from metadata (`replaces`, `replaced_by`) and from a table given to training (`Trainer.Relations`, CLI `-relations relations.json`), such as the equivalence table between an old code and a new one:

```json
[{"from": {"doc": "KUHP", "article": "378"}, "to": {"doc": "UU 1/2023", "article": "492"}, "rel": "replaced_by"}]
```

At runtime:

- a query naming a provision ("Pasal 378 KUHP") reaches the units that cite it, and the units citing what replaced it;
- when a top unit cites only provisions that were replaced, a unit citing the replacement is placed right after it;
- the status marker names the replacement, from the unit's own metadata or from the relations of what it cites.

### Updating a pack

A chunk's ID is a hash of its document name, heading path and text, so editing one paragraph changes one ID and no other. `Trainer.Update` (CLI `train -from old.persona`) trains the next version:

```sh
openpersona train -from packs/yustisia.persona -spec spec.json -src law/ -out packs/yustisia.persona -cache cache.db -keep-history
```

- Chunks whose content did not change keep their extraction (stored in the pack) and their vectors (reused when the same model embedded the same text). Only new and edited passages go to the model and the embedder. An unchanged identity core is reused.
- The version's patch number is raised when the spec does not give a higher one.
- `KeepHistory` (`-keep-history`) keeps units whose material left the corpus, marked `removed` (not in force), instead of dropping them.
- The report's `changes` lists sources added, changed and removed, and chunks and units added, changed and removed; the pack's `changelog` gains an entry and `knowledge_as_of` (`Trainer.KnowledgeAsOf`, CLI `-as-of`) records how current the material is.
- `openpersona diff old.persona new.persona [-v]` (`persona.Diff`) shows what changed between any two packs, including units whose status or dates changed.

Packs trained before chunk records existed can be updated too: their extraction is matched by chunk title and text.

`Trainer.Cache` (CLI `-cache cache.db`, `persona.OpenCache`) keeps extraction replies and embeddings by content across runs and personas. The extraction key is the chunk, the extraction prompt, the model name and the brief: set `Trainer.BriefVersion` (or `Trainer.Brief`) so that rewording the spec's description does not invalidate it.

### Extraction backends

| Backend | CLI | What it does |
|---|---|---|
| `APIBackend` | `-mode api` (default) | calls the extraction model, `Concurrency` at a time; a reply the domain's `Trainer.Validate` hook rejects is sent back once with the reason |
| `CacheOnlyBackend` | `-mode offline` | no call at all: succeeds only when every chunk is in the cache or the previous pack |
| `HandoffBackend` | `-mode handoff -handoff dir` | hands the work to an outside model (an agent in a coding tool, a batch API) through files |

A handoff run writes `dir/pending/*.xml`: each batch holds the instructions, the name of the reply file to write, and one `<job id="...">` per chunk. Whoever processes a batch writes `dir/replies/<batch>.json` as `{"<job id>": {"units": [...]}, ...}`; the next run validates every reply (`persona.ValidateReply`: known kinds, title, body, tags, `meta`; then `Trainer.Validate`), accepts the valid ones, lists the rejected ones in `dir/manifest.json` and in a `<redo>` element of the next batch, and exits with the number of jobs pending. The identity core is the last job. Reply files are kept, so they also serve as a cache.

### Boilerplate

A passage that appears in at least `Trainer.BoilerplateMin` (default 3) different documents, such as a disclaimer at the top of every article, is extracted once and linked to every copy (`Boilerplate: "once"`, the default), or left out (`"skip"`, CLI `-boilerplate skip`). After extraction, units of one kind whose bodies open with the same text are merged. The report counts both.

### Embeddings

What is embedded is a unit's title, body, tags and cited provisions. Requests carry `Trainer.EmbedBatch` texts (default 96); a request that fails is split in half and retried down to single texts. The report gives the texts embedded, the vectors reused and the estimated tokens.

### Spending limits

`Trainer.MaxSpendUSD` with `ExtractPrice` and `EmbedPrice` (CLI `-max-spend 5 -extract-price 0.8,4 -embed-price 0.02`, dollars per million tokens) stops training cleanly at the limit: before a call starts its estimated cost is reserved, counting every call in flight, and a call that does not fit is not made. Training returns a `*persona.BudgetError` with the work left; with a cache, running again continues where it stopped. `server.Server.Budget` (CLI `serve -max-spend 20 -chat-price 0.15,0.6`) does the same for the chat model, failing requests over the limit with `unavailable`. The mechanism is `llm.Budget`, usable around any client.

### Evaluation

An eval set is a JSON list of held-out questions with the facts a good answer needs:

```json
[{"q": "Saya mau beli server 40 juta, siapa yang menyetujui?", "expect": ["CFO", "25.000.000"]},
 {"q": "Pasal penipuan yang berlaku?", "expect": ["empat tahun"], "gold": [{"doc": "UU 1/2023", "article": "492"}], "set": "holdout"}]
```

`"a|b"` accepts either string. Matching ignores case, spaces and punctuation. `gold` lists the provisions a correct answer rests on; **gold reach** is the share of them that reached the context (cited by a retrieved unit, or written in its text). It separates a retrieval miss from an answering mistake. `set` names the question set; results are reported per set as well as overall. Two ways to run it:

```sh
openpersona train ... -eval eval.json          # scored before freezing; stored in the pack
openpersona eval -pack fina.persona -set eval.json [-answer] [-v] [-as-of 2026-06-01]
```

Retrieval scoring needs no chat model (only a query embedding when the pack has vectors). `-answer` also asks the chat model each question and checks the answers: one call per question. Evaluation is strict: if semantic search fails (a wrong key), it errors instead of scoring a silently degraded retrieval.

A **quality gate** (`Trainer.MinEval`, CLI `-gate`) refuses to write a pack below it:

```json
{"set": "holdout", "min_coverage": 0.8, "min_passed": 0.6, "min_gold_reach": 0.9, "no_regression": true}
```

`no_regression` also fails an update whose coverage or gold reach falls below the previous pack's.

### Silent degradation

Semantic search is an optional channel: when the query embedding fails, retrieval continues lexically. That failure is now reported: `Knowledge.Warnings` (and `warnings` in the API response) names the failed channel and its error, and `RetrieveOptions.Strict` turns it into an error.
