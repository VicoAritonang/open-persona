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
| `nodes` | `core` (identity block), knowledge units (`principle`, `rule`, `procedure`, `concept`, `reference`, `example`), `source` (verbatim training chunks), `entity` (tags) |
| `edges` | unit → source (`source`), unit → tag (`mentions`) |
| `nodes_fts` | BM25 index (contentless) |
| `vectors` | embeddings, when trained with an embedding model |
| meta `spec` | the persona spec, including `id` and `version` |
| meta `report`, `eval` | training report; held-out evaluation results |
| meta `trained_at`, `train_model`, `embed_model` | provenance |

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

### Evaluation

An eval set is a JSON list of held-out questions with the facts a good answer needs:

```json
[{"q": "Saya mau beli server 40 juta, siapa yang menyetujui?", "expect": ["CFO", "25.000.000"]}]
```

`"a|b"` accepts either string. Matching ignores case, spaces and punctuation. Two ways to run it:

```sh
openpersona train ... -eval eval.json          # scored before freezing; stored in the pack
openpersona eval -pack fina.persona -set eval.json [-answer] [-v]
```

Retrieval scoring needs no chat model (only a query embedding when the pack has vectors). `-answer` also asks the chat model each question and checks the answers: one call per question.
