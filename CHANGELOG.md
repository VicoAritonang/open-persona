# Changelog

All notable changes to the OpenPersona library (`go.vicoworks.com/open-persona`). The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow [Semantic Versioning](https://semver.org). Before v1.0.0, a minor release may change the Go API; such changes are listed under "Changed" or "Removed" with how to migrate. The wire API (`/v1`, `openpersona.v1`) and the pack format stay compatible regardless.

The hosted platform (web app and backend) lives in its own repository, [open-persona-app](https://github.com/VicoAritonang/open-persona-app), with its own changelog.

## [Unreleased]

### Added

- **Unit metadata and validity.** A unit can carry `persona.UnitMeta`: the provisions it cites, a domain status, `valid_from`/`valid_until`, what it replaces and what replaced it, and extra fields. It comes from the source's front matter, from the extraction model (`meta` per unit; `Trainer.Instructions`), and from the `Trainer.Annotate` hook. Dates are mirrored in the graph's bitemporal columns. `RetrieveOptions.AsOf` (API `as_of`) judges validity at a date, and `RetrieveDefaults.Validity` decides what happens to knowledge not in force: `demote` (default, `Demote` factor 0.25), `filter` or `off`. Packs without metadata behave as before; the pack format is unchanged.
- **Front matter.** `persona.ParseSource` reads a `---` block (`doc`, `status`, `valid_from`, `valid_until`, `replaced_by`, `replaces`, anything else to `extra`) into `Source.Meta`, which every unit of the source inherits. The CLI reads it from every source file. Changing front matter does not trigger extraction. The report counts units per status (`by_status`).
- **Status in the context and the API.** `Knowledge.Text` marks units not in force, with their replacement (`[rule][repealed; not in force since 2026-01-02; replaced by: ...]`), in words a pack can set (`RetrieveDefaults.Labels`). API items gain `status`, `citations`, `valid_from`, `valid_until` and `replaced_by` (HTTP, gRPC `Item` fields 9-13, `openpersona.Unit`, `local`).
- **Citations and replacements.** `Spec.Citations` patterns (data, carried by the pack) or a `CitationParser` turn references to provisions into canonical nodes with `cites` edges; `Trainer.Relations` and unit metadata link provisions (`replaced_by`). A query naming a provision reaches the units that cite it and those citing its replacement; a unit citing only replaced provisions is followed by a unit citing the replacement.
- **Incremental training.** Chunk IDs are content hashes. `Trainer.Update` (CLI `train -from`) reuses the extraction and vectors of unchanged chunks from the previous pack, keeps removed units as history with `KeepHistory`, raises the patch version, and reports `Changes`. `Trainer.Cache` (`persona.OpenCache`, CLI `-cache`) keeps extraction replies and embeddings by content; `Trainer.Brief`/`BriefVersion` keep the cache valid when the spec's description changes.
- **Extraction backends.** `Trainer.Backend`: `APIBackend` (the previous behavior), `CacheOnlyBackend` (CLI `-mode offline`) and `HandoffBackend` (CLI `-mode handoff`), which hands the work to an outside model through batch files and validates the replies (`persona.ValidateReply`; the domain's `Trainer.Validate` hook), listing rejected ones for redo.
- **Warnings and strict retrieval.** `Knowledge.Warnings` (API `warnings`) names optional channels that failed, such as semantic search with a bad key; `RetrieveOptions.Strict` makes that an error. `recall.FuseWarn` reports them. Evaluation is strict.
- **Boilerplate and near-duplicates.** A passage repeated in 3+ documents is extracted once (`Trainer.Boilerplate`: `once`, `skip`, `keep`); units of one kind whose bodies open alike are merged.
- **Synonyms and siblings.** `RetrieveDefaults.Synonyms` add terms to the lexical search when a query matches. `RetrieveDefaults.Siblings` / `RetrieveOptions.Siblings` add units from the same passage or citing neighbouring articles of the same document.
- **Rank rules on metadata.** `RankRule.MetaMatch` matches status, kind, citations, replacements, validity at the query's date, or extra fields.
- **Embeddings.** `Trainer.EmbedBatch`; failing requests are split and retried; embedded text includes tags and citations; vectors are reused from the cache and the previous pack; the report counts texts and estimated tokens.
- **Evaluation.** `EvalCase.Gold` (provisions) and the "gold reach" metric, named sets (`EvalCase.Set`, results per set), and a quality gate (`Trainer.MinEval`, CLI `-gate`) that refuses to write a pack below thresholds or below the previous pack.
- **Knowledge versions.** The manifest records `knowledge_as_of` (`Trainer.KnowledgeAsOf`, CLI `-as-of`) and a `changelog` of builds. `persona.Diff` and `openpersona diff` compare two packs. `inspect -changelog`.
- **Date tool.** `openpersona.NewDateTool`: business days with a holiday calendar, calendar days, weeks, months (clamped to the month's end), years, days between dates.
- **Spending limits.** `llm.Budget` caps spending across parallel calls, reserving each call's estimate before it starts (`llm.WithBudget`, `llm.EmbedWithBudget`). `Trainer.MaxSpendUSD` stops training cleanly with a `*persona.BudgetError`; `server.Server.Budget` caps the chat model (CLI `serve -max-spend`).
- `graph.Store.Lookup`, `Vectors`, `IncomingAny`, `InDegreeAny`; `recall.ViaEntitiesRels`; `llm.ExtractJSON`.
- **Rank rules.** `persona.RetrieveDefaults.Rules` (`[]RankRule`) and `Pool`: a pack can rescale retrieval scores by regular expressions over an item's title and opening text, conditioned on the query (`if_query`, `unless_query`), so a pack that mixes current and outdated material ranks the current first. With rules set, retrieval fetches `Pool`× candidates (default 3) and drops near-duplicates. `RetrieveOptions.NoRules` turns them off per call. Rules are validated at `Train` and `Open`. The wire API carries them (`openpersona.v1.RankRule`).
- **gRPC.** `server/rpc` serves the API as `openpersona.v1.PersonaService` and `openpersona.v1.MemoryService` (gRPC, gRPC-Web and Connect on the same port as HTTP), with the standard health service and optional reflection. `openpersona serve` mounts it and accepts cleartext HTTP/2.
- **API contract.** `api/openapi.yaml` (OpenAPI 3.1, served at `GET /openapi.yaml`) and `api/proto/openpersona/v1` (Protobuf), with generated Go code in `api/gen`. CI checks Protobuf style and breaking changes, regenerates the code, and tests that the server serves exactly the documented routes and error codes.
- **Error codes.** Every HTTP error body carries a stable `code` next to `error` (`invalid_argument`, `unauthenticated`, `permission_denied`, `not_found`, `unavailable`, `unimplemented`, `upstream`, `internal`); `openpersona.APIError.Code` exposes it. Streaming errors carry it too. `503` responses set `Retry-After`.
- `server.Server` exposes its operations (`Knowledge`, `Chat`, `SubmitJob`, `Job`, `ListPersonas`, `Manifest`, `AddMessages`, `SearchMemory`, `Authenticate`) for other transports, and `Mount` for extra handlers.
- `local` package: `local.Open` and `local.Fetch` run a pack in process.
- `openpersona version`; binaries report their module version.
- The Release workflow updates an existing release (assets and notes) when a tag is pushed again, instead of failing.
- `NOTICE`, `CONTRIBUTING.md`, `SECURITY.md`, this changelog, a `Makefile`, Dependabot.

### Changed

- Training defaults that change a fresh pack slightly: boilerplate repeated across 3+ documents is extracted once (`Trainer.Boilerplate: "keep"` restores the old behavior); units of one kind whose bodies open with the same text are merged; the embedded text of a unit includes its tags and citations. `Report.Entities` counts tag entities only (citations are `Report.Citations`).
- Persona retrieval searches every unit, including those whose validity ended, and judges validity itself at `RetrieveOptions.AsOf`.
- `RankRule.Match` may be empty when `MetaMatch` is set.
- **The root package no longer compiles the storage engine.** `openpersona.NewClient` and the `Persona` interface depend on the standard library only (a client-only binary went from 7.6 MB to 3.5 MB). Migrate: `openpersona.Open` → `local.Open`; `openpersona.LocalOptions` → `local.Options`; `*openpersona.Local` → `*local.Persona`; `client.OpenLocal(ctx, id, dir, opt)` → `local.Fetch(ctx, client, id, dir, opt)`; `openpersona.ErrNoChatModel` → `local.ErrNoChatModel`.
- `openpersona.Info` is its own struct instead of an alias of `persona.Spec` (same JSON fields, without the retrieval defaults).
- `Client.Download` verifies the pack's file header itself instead of opening it as a database. The download chunk size is the exported `openpersona.DownloadChunk`.
- Package `cloud` is merged into `server`: `cloud.Principal` → `server.Principal`, likewise `Authenticator`, `StaticKey`, `AnyOf`, `Job`, `JobStore`, `MemoryJobs`, `Usage`, `UsageRecorder`, the `Scope*` and `Job*` constants, `ErrUnauthorized`, `ErrNotFound` and `NewID`; `cloud.Open` → `server.OpenAccess`.
- `server.Server.Chat` (the model) is renamed `ChatModel`; `Chat` is now the operation.
- `knowledge` rejects `units` above 64 or `sources` above 16 with `400` (it already did) and negative values too.

### Removed

- The Postgres registry (`registry`), the AWS Lambda command and the AWS deployment moved to the hosted platform, now its own repository ([open-persona-app](https://github.com/VicoAritonang/open-persona-app)), as did the CLI's `registry`, `push`, `pull` and `keys` commands and `serve -cloud` / `serve -registry`. The library's go.mod no longer requires pgx or the AWS SDK.

### Fixed

- `graph.Store.Insert` looks up keyed nodes through the `nodes_key` index; building a large pack is no longer quadratic (a 65k-node pack: 46 minutes → 20 seconds).

## [0.1.1] - 2026-11-16

### Added

- Apache-2.0 license.

## [0.1.0] - 2026-11-16

First tagged version under the import path `go.vicoworks.com/open-persona`: the persona and memory engines, the CLI, the HTTP and MCP server, the Go client (hosted and local), the Postgres registry and the AWS deployment.

[Unreleased]: https://github.com/VicoAritonang/open-persona/compare/v0.1.1...HEAD
[0.1.1]: https://github.com/VicoAritonang/open-persona/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/VicoAritonang/open-persona/releases/tag/v0.1.0
