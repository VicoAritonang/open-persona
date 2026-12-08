// Package persona builds and serves trained personas.
//
// A persona is knowledge compiled once, in a controlled environment, into a
// frozen knowledge graph (a "pack": one read-only file). At runtime nothing
// is ever written: each request retrieves the relevant slice of the graph and
// renders it, under an always-on identity core, as the system prompt. It is a
// <role> prompt with depth: the role stays small, the discipline behind it
// can be as large as the source material.
package persona

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"go.vicoworks.com/open-persona/graph"
	"go.vicoworks.com/open-persona/internal/textutil"
	"go.vicoworks.com/open-persona/llm"
)

// Node kinds in a persona pack.
const (
	KindCore      graph.Kind = "core"      // identity, always in the prompt
	KindPrinciple graph.Kind = "principle" // guiding stance
	KindRule      graph.Kind = "rule"      // hard constraint: WHEN ... THEN ...
	KindProcedure graph.Kind = "procedure" // ordered steps
	KindConcept   graph.Kind = "concept"   // definition, formula, framework
	KindReference graph.Kind = "reference" // specific reference information
	KindExample   graph.Kind = "example"   // worked case
	KindSource    graph.Kind = "source"    // verbatim chunk of training material
)

// UnitKinds are the kinds of compiled knowledge units.
var UnitKinds = []graph.Kind{KindPrinciple, KindRule, KindProcedure, KindConcept, KindReference, KindExample}

// scope is the single namespace inside a pack.
const scope = "persona"

// Spec is the brief a persona is trained from. It is stored in the pack.
type Spec struct {
	// ID is the persona's stable identifier in a registry: lowercase
	// letters, digits and hyphens (default: derived from Name).
	ID string `json:"id,omitempty"`
	// Version identifies this build of the persona, as semantic versioning
	// ("1.2.0"; default "0.1.0"). A registry treats id@version as immutable,
	// so retraining on changed material means a new version.
	Version     string   `json:"version,omitempty"`
	Name        string   `json:"name"`
	Role        string   `json:"role"`                  // e.g. "Senior finance controller"
	Description string   `json:"description,omitempty"` // whom it serves, what it is responsible for
	Expertise   []string `json:"expertise,omitempty"`   // the areas it covers; questions outside them are out of scope
	Tone        string   `json:"tone,omitempty"`        // e.g. "precise, calm, direct"
	Language    string   `json:"language,omitempty"`    // answer language; empty = follow the user
	Boundaries  []string `json:"boundaries,omitempty"`  // things it must never do
	Author      string   `json:"author,omitempty"`      // who trained it (team, lab)
	// Retrieve sets this persona's default retrieval budget. A broad
	// persona (a travel planner whose one request touches visas, transport,
	// food and events) needs more units per prompt than a narrow one.
	// Optional; RetrieveOptions passed at runtime still win.
	Retrieve *RetrieveDefaults `json:"retrieve,omitempty"`
	// Citations are the patterns that find references to provisions in
	// text, both in training (citation nodes, cites edges) and in queries.
	// Optional; a Trainer.Citations or Persona.Citations parser replaces
	// them.
	Citations []CitationPattern `json:"citations,omitempty"`
}

// RetrieveDefaults is a pack's default retrieval budget and ranking policy.
type RetrieveDefaults struct {
	Units   int `json:"units,omitempty"`   // knowledge units per prompt (runtime default 8)
	Sources int `json:"sources,omitempty"` // verbatim excerpts per prompt (runtime default 2; -1 for none)
	// Rules adjust ranking (see RankRule). With rules set, retrieval
	// fetches Pool times the budget, applies the rules, drops
	// near-duplicates, and keeps the best.
	Rules []RankRule `json:"rules,omitempty"`
	Pool  int        `json:"pool,omitempty"` // candidate multiplier when Rules are set (default 3)
	// Validity is what retrieval does with units that do not apply at the
	// query's date (RetrieveOptions.AsOf): "demote" (default) multiplies
	// their score by Demote, "filter" drops them, "off" ignores dates.
	Validity string  `json:"validity,omitempty"`
	Demote   float64 `json:"demote,omitempty"` // factor for "demote" (default 0.25)
	// Synonyms add terms to the lexical search when the query matches,
	// bridging everyday words and the corpus's terms of art.
	Synonyms []SynonymRule `json:"synonyms,omitempty"`
	// Siblings is how many related units (from the same source passage, or
	// citing neighbouring provisions of the same document) retrieval may
	// add after the top units (default 0).
	Siblings int `json:"siblings,omitempty"`
	// Labels replace the words of the status markers in Knowledge.Text:
	// "in_force_from", "not_in_force_since", "replaced_by".
	Labels map[string]string `json:"labels,omitempty"`
}

// Source is one training document (markdown or plain text).
type Source struct {
	Name string
	Text string
	// Meta describes the whole document; every unit extracted from it
	// inherits it (see ParseSource for the keys). Optional.
	Meta map[string]string
}

// Trainer compiles sources into a pack.
type Trainer struct {
	// LLM extracts knowledge and writes the identity core, through an
	// APIBackend. Not needed when Backend is set.
	LLM llm.Client
	// Backend runs the model calls (default: an APIBackend over LLM). Use
	// HandoffBackend to have an outside model do the extraction, or
	// CacheOnlyBackend to rebuild from the cache without any call.
	Backend Backend
	// Cache keeps extraction replies and embeddings by content, so a chunk
	// that did not change is never extracted or embedded twice. Optional.
	Cache Cache
	// Concurrency is the number of chunks extracted in parallel (default 6).
	Concurrency int
	// ChunkTokens is the target chunk size of the source material (default 700).
	ChunkTokens int
	// Brief introduces the persona to the extraction model (default: the
	// spec's name, role and description). It is part of every chunk's
	// cache key; set BriefVersion to key the cache on a version name
	// instead, so rewording the brief or the spec does not invalidate it.
	Brief        string
	BriefVersion string
	// Instructions are added to the extraction prompt, for a domain's own
	// requirements ("Add meta.citations to every unit: ..."). The model may
	// return a "meta" object per unit (UnitMeta); it is kept.
	Instructions string
	// Annotate fills in or corrects a unit's metadata after extraction,
	// deterministically or with a cheap model. src is the document the
	// unit came from. Optional.
	Annotate func(ctx context.Context, u *Unit, src Source) error
	// Validate is a domain check of every extracted unit ("a citation must
	// name the statute"). A failing unit fails its chunk's reply: the API
	// backend asks once more with the reason, the handoff backend lists it
	// for redo. Optional.
	Validate func(u *Unit) error
	// Citations finds references to provisions in units (default: the
	// spec's Citations patterns). Each becomes a citation node, linked to
	// the units that cite it.
	Citations CitationParser
	// Relations link citation nodes, such as the equivalence table between
	// an old code and its replacement.
	Relations []CitationRelation
	// Boilerplate is what happens to a chunk whose text appears in at least
	// BoilerplateMin different sources (default 3), such as a disclaimer
	// repeated on every page: "once" (default) extracts it once and links
	// the result to every copy, "skip" leaves it out, "keep" treats every
	// copy as new material.
	Boilerplate    string
	BoilerplateMin int
	// KeepHistory makes Update keep units whose material left the corpus,
	// marked removed (not in force), instead of dropping them.
	KeepHistory bool
	// KnowledgeAsOf is the date the material is current as of (default:
	// the training date). It is recorded in the pack's manifest.
	KnowledgeAsOf time.Time
	// Embedder adds vectors to the pack so retrieval can match by meaning,
	// not only by words. Optional. EmbedModel names it ("provider:model")
	// and is recorded in the pack: queries must be embedded by the same model.
	Embedder   llm.Embedder
	EmbedModel string
	// EmbedBatch is the number of texts per embedding request (default 96).
	// A request that fails is split in half and retried.
	EmbedBatch int
	// TrainModel names the extraction model ("provider:model"). Optional;
	// it is recorded in the pack for provenance.
	TrainModel string
	// Eval is a held-out question set scored against the pack before it is
	// frozen; the result is stored in the pack. Optional.
	Eval []EvalCase
	// MinEval fails training, before the pack is written, when the
	// evaluation falls below its thresholds or below the previous pack.
	MinEval *EvalGate
	// MaxSpendUSD stops training cleanly once the model calls would cost
	// more, counting the calls in flight (see llm.Budget); 0 means no limit.
	// ExtractPrice and EmbedPrice are the models' prices.
	MaxSpendUSD  float64
	ExtractPrice llm.Price
	EmbedPrice   llm.Price
	// Logf receives progress messages. Optional.
	Logf func(format string, args ...any)
}

// Report summarizes a training run.
type Report struct {
	Sources  int            `json:"sources"`
	Chunks   int            `json:"chunks"`
	Units    int            `json:"units"`
	Entities int            `json:"entities"`
	ByKind   map[string]int `json:"by_kind"`
	// ByStatus counts units per metadata status ("" = none).
	ByStatus  map[string]int `json:"by_status,omitempty"`
	Citations int            `json:"citations,omitempty"` // citation nodes
	// Extracted is the number of chunks sent to the model in this run;
	// Reused the number whose extraction came from the cache or the
	// previous pack.
	Extracted   int `json:"extracted"`
	Reused      int `json:"reused,omitempty"`
	Boilerplate int `json:"boilerplate,omitempty"` // chunks recognized as boilerplate
	Merged      int `json:"merged,omitempty"`      // near-duplicate units merged into another
	Dropped     int `json:"dropped,omitempty"`     // extracted units without a title or body
	Retired     int `json:"retired,omitempty"`     // removed units kept as history (KeepHistory)
	// Embedded is the number of texts embedded in this run, EmbedReused
	// the number of vectors taken from the cache or the previous pack.
	Embedded    int      `json:"embedded,omitempty"`
	EmbedReused int      `json:"embed_reused,omitempty"`
	EmbedTokens int64    `json:"embed_tokens,omitempty"` // estimated tokens embedded
	SpentUSD    float64  `json:"spent_usd,omitempty"`    // with prices set
	Changes     *Changes `json:"changes,omitempty"`      // what Update changed
	Eval        *EvalSummary
}

// Changes is what an Update changed relative to the previous pack.
type Changes struct {
	From           string   `json:"from"` // the previous pack's version
	SourcesAdded   []string `json:"sources_added,omitempty"`
	SourcesChanged []string `json:"sources_changed,omitempty"`
	SourcesRemoved []string `json:"sources_removed,omitempty"`
	ChunksKept     int      `json:"chunks_kept"`
	ChunksAdded    int      `json:"chunks_added"`
	ChunksRemoved  int      `json:"chunks_removed"`
	UnitsAdded     int      `json:"units_added"`
	UnitsChanged   int      `json:"units_changed"`
	UnitsRemoved   int      `json:"units_removed"`
}

// ChangelogEntry is one build in a pack's history.
type ChangelogEntry struct {
	Version       string    `json:"version"`
	TrainedAt     time.Time `json:"trained_at"`
	KnowledgeAsOf time.Time `json:"knowledge_as_of,omitzero"`
	Units         int       `json:"units"`
	Changes       *Changes  `json:"changes,omitempty"`
}

// rawUnit is a unit as the model extracted it from one chunk.
type rawUnit struct {
	Kind  string    `json:"kind"`
	Title string    `json:"title"`
	Body  string    `json:"body"`
	Tags  []string  `json:"tags,omitempty"`
	Meta  *UnitMeta `json:"meta,omitempty"`
}

// unit is a compiled unit: raw units merged across chunks.
type unit struct {
	rawUnit
	meta   UnitMeta
	chunks []int // indexes of the chunks it came from
}

// chunkRecord is stored as the Meta of a source node: what the chunk is
// and what was extracted from it, so Update can reuse the extraction.
type chunkRecord struct {
	ID     string    `json:"id"`
	Source string    `json:"source"`
	Meta   *UnitMeta `json:"meta,omitempty"` // inherited from the source document
	Units  []rawUnit `json:"units"`
	SameAs string    `json:"same_as,omitempty"` // a boilerplate copy of this chunk
}

type chunk struct {
	id, title, text string
	src             int
	rep             int  // index of the chunk whose extraction this one shares (itself if none)
	skip            bool // boilerplate left out
}

// chunkID is the stable identity of a chunk: a hash of its document, its
// heading path and its text. Editing one passage changes only its own ID.
func chunkID(source, heading, text string) string {
	return hashOf("chunk", source, heading, text)[:16]
}

const extractPrompt = `You are compiling the working knowledge of a professional persona into a knowledge graph.

From the SOURCE TEXT, extract every piece of knowledge this persona needs in order to do its job with discipline. Give each one a kind:
- principle: a value or guiding stance that shapes judgment.
- rule: a hard constraint, threshold or obligation. Write it as "WHEN <condition> THEN <required action>" and keep exact numbers, limits and deadlines.
- procedure: an ordered way of doing a task. Write numbered steps.
- concept: the definition of a term, formula or framework.
- reference: specific reference information (figures, names, codes, contacts, dates).
- example: a worked case that shows the knowledge applied.

Requirements:
- Self-contained: every unit must be understandable without the source text.
- Faithful: never invent, generalize beyond, or soften the source. Keep numbers, names and conditions exact.
- Complete: keep every detail that could change a decision.
- "title": a short, specific name (3-8 words). "tags": 1-5 key terms the unit is about.
- Write in the language of the source text.

Return JSON: {"units":[{"kind":"...","title":"...","body":"...","tags":["..."]}]}
Return {"units":[]} if the text contains no usable knowledge.`

const corePrompt = `You are writing the core identity of an AI persona. It sits at the top of every system prompt, so it must be compact (under 300 words in total) and hold only what should shape EVERY answer. Detailed rules are retrieved separately, per question - do not list them here.

From the persona brief and its extracted principles and rules, return JSON:
{"identity": "2-4 sentences in the second person (\"You are ...\"): who the persona is, whom it serves, what it is responsible for",
 "principles": ["the 5-8 most important operating principles, one imperative sentence each"],
 "style": "1-3 sentences on tone and on how answers should be structured"}

Stay faithful to the material; never invent policy.`

// embedTextVersion names the embedText formula; a pack records it so
// Update knows which vectors it can reuse.
const embedTextVersion = "2"

// Train compiles sources into a frozen pack at outPath, replacing any
// existing file there. Chunks are processed in parallel; the pack is only
// written if every step succeeds.
func (t *Trainer) Train(ctx context.Context, spec Spec, sources []Source, outPath string) (*Report, error) {
	return t.build(ctx, spec, sources, outPath, nil)
}

// Update trains a new version of the pack at prevPath on changed sources
// and writes it to outPath (which may be prevPath). Chunks whose content
// did not change keep their extraction and their vectors; only new and
// edited passages go to the model and the embedder. When spec.Version is
// empty or not above the previous version, the previous version's patch
// number is raised. The report's Changes say what changed, and the pack's
// changelog gains an entry.
func (t *Trainer) Update(ctx context.Context, prevPath string, spec Spec, sources []Source, outPath string) (*Report, error) {
	prev, err := loadPrevious(ctx, prevPath)
	if err != nil {
		return nil, err
	}
	defer prev.close()
	if spec.ID == "" {
		spec.ID = prev.spec.ID
	}
	if spec.Version == "" || (CheckVersion(spec.Version) == nil && CheckVersion(prev.spec.Version) == nil && CompareVersions(spec.Version, prev.spec.Version) <= 0) {
		spec.Version = bumpPatch(prev.spec.Version)
	}
	return t.build(ctx, spec, sources, outPath, prev)
}

// bumpPatch raises the patch number of a version ("1.2.3" -> "1.2.4"),
// dropping any pre-release; an invalid version becomes "0.1.0".
func bumpPatch(v string) string {
	if CheckVersion(v) != nil {
		return "0.1.0"
	}
	core, _, _ := strings.Cut(v, "-")
	core, _, _ = strings.Cut(core, "+")
	var major, minor, patch int
	fmt.Sscanf(core, "%d.%d.%d", &major, &minor, &patch)
	return fmt.Sprintf("%d.%d.%d", major, minor, patch+1)
}

func (t *Trainer) logf(format string, args ...any) {
	if t.Logf != nil {
		t.Logf(format, args...)
	}
}

func (t *Trainer) build(ctx context.Context, spec Spec, sources []Source, outPath string, prev *previousPack) (*Report, error) {
	if err := spec.normalize(); err != nil {
		return nil, err
	}
	parser := t.Citations
	if parser == nil && len(spec.Citations) > 0 {
		var err error
		if parser, err = NewPatternParser(spec.Citations); err != nil {
			return nil, err
		}
	}
	var budget *llm.Budget
	if t.MaxSpendUSD > 0 || t.ExtractPrice != (llm.Price{}) || t.EmbedPrice != (llm.Price{}) {
		budget = &llm.Budget{MaxUSD: t.MaxSpendUSD}
	}
	backend := t.Backend
	if backend == nil {
		if t.LLM == nil {
			return nil, errors.New("persona: Trainer.LLM or Trainer.Backend is required")
		}
		model := t.LLM
		if budget != nil {
			model = llm.WithBudget(model, budget, t.ExtractPrice)
		}
		backend = &APIBackend{LLM: model, Concurrency: t.Concurrency, Logf: t.Logf}
	}
	embedder := t.Embedder
	if embedder != nil && budget != nil {
		embedder = llm.EmbedWithBudget(embedder, budget, t.EmbedPrice)
	}
	chunkTokens := t.ChunkTokens
	if chunkTokens <= 0 {
		chunkTokens = 700
	}
	now := time.Now().UTC()
	report := &Report{Sources: len(sources), ByKind: map[string]int{}}

	// 1. Chunk. Each chunk keeps its heading path as its title, so it
	// carries its document context into both the prompt and the index.
	srcMeta := make([]UnitMeta, len(sources))
	var chunks []chunk
	seen := map[string]bool{}
	for si, src := range sources {
		m, err := sourceUnitMeta(src.Meta, parser)
		if err != nil {
			return nil, fmt.Errorf("persona: source %s: %w", src.Name, err)
		}
		srcMeta[si] = m
		for _, c := range textutil.ChunkMarkdown(src.Text, chunkTokens) {
			title := src.Name
			if c.Heading != "" {
				title += " > " + c.Heading
			}
			id := chunkID(src.Name, c.Heading, c.Text)
			if seen[id] { // the same passage twice under the same heading
				continue
			}
			seen[id] = true
			chunks = append(chunks, chunk{id: id, title: title, text: c.Text, src: si, rep: len(chunks)})
		}
	}
	if len(chunks) == 0 {
		return nil, errors.New("persona: no source text to train on")
	}
	report.Chunks = len(chunks)
	if err := t.markBoilerplate(chunks, report); err != nil {
		return nil, err
	}
	t.logf("training %s@%s: %d sources, %d chunks", spec.ID, spec.Version, len(sources), len(chunks))

	// 2. Extract: reuse what the previous pack or the cache holds, send the
	// rest to the backend.
	brief := t.Brief
	if brief == "" {
		brief = fmt.Sprintf("Persona: %s - %s. %s", spec.Name, spec.Role, spec.Description)
	}
	system := extractPrompt
	if s := strings.TrimSpace(t.Instructions); s != "" {
		system += "\n\nAdditional requirements:\n" + s
	}
	briefKey := t.BriefVersion
	if briefKey == "" {
		briefKey = brief
	}
	extracted := make([][]rawUnit, len(chunks))
	cacheKey := make(map[string]string)
	index := make(map[string]int)
	var jobs []Job
	for i, c := range chunks {
		if c.rep != i || c.skip {
			continue
		}
		if units, ok := prev.extraction(c); ok {
			extracted[i] = units
			report.Reused++
			continue
		}
		key := "extract:" + hashOf(system, briefKey, t.TrainModel, c.title, c.text)
		if units, ok, err := t.cachedUnits(ctx, key); err != nil {
			return nil, err
		} else if ok {
			extracted[i] = units
			report.Reused++
			continue
		}
		cacheKey[c.id], index[c.id] = key, i
		jobs = append(jobs, Job{ID: c.id, Kind: JobExtract, Title: c.title, System: system,
			User: brief + "\n\nSOURCE: " + c.title + "\n\nSOURCE TEXT:\n" + c.text})
	}
	var mu sync.Mutex
	accept := func(id, reply string) error {
		units, dropped, err := t.parseExtraction(reply)
		if err != nil {
			return err
		}
		i, ok := index[id]
		if !ok {
			return fmt.Errorf("unknown job %s", id)
		}
		if t.Cache != nil {
			data, _ := json.Marshal(units)
			if err := t.Cache.Put(ctx, cacheKey[id], data); err != nil {
				return fmt.Errorf("cache: %w", err)
			}
		}
		mu.Lock()
		extracted[i] = units
		report.Dropped += dropped
		mu.Unlock()
		return nil
	}
	report.Extracted = len(jobs)
	if len(jobs) > 0 {
		t.logf("extracting %d chunks (%d reused)", len(jobs), report.Reused)
		if err := backend.Run(ctx, jobs, accept); err != nil {
			if budget != nil && errors.Is(err, llm.ErrBudget) && t.Cache == nil {
				t.logf("note: no Trainer.Cache is set, so the extractions of this run are lost; set one to resume")
			}
			return nil, err
		}
	}

	// 3. Reduce: merge units across chunks.
	units := t.reduce(chunks, extracted, report)
	if len(units) == 0 {
		return nil, errors.New("persona: no knowledge could be extracted from the sources")
	}

	// 4. Metadata: the source's, then the model's, then citations found in
	// the text, then the domain's annotation.
	for _, u := range units {
		c := chunks[u.chunks[0]]
		m := srcMeta[c.src].clone()
		if u.Meta != nil {
			m.overlay(*u.Meta)
		}
		if parser != nil {
			m.Citations = mergeCitations(m.Citations, parser.Parse(u.Title+"\n"+u.Body))
		}
		if t.Annotate != nil {
			pu := Unit{Kind: u.Kind, Title: u.Title, Body: u.Body, Tags: u.Tags, Meta: m}
			if err := t.Annotate(ctx, &pu, sources[c.src]); err != nil {
				return nil, fmt.Errorf("persona: annotate %q: %w", u.Title, err)
			}
			u.Kind, u.Title, u.Body, u.Tags, m = string(normalizeKind(pu.Kind)), pu.Title, pu.Body, pu.Tags, pu.Meta
		}
		u.meta = m
	}

	// 5. Synthesize the identity core from the brief and the principles/rules.
	core, coreInput, err := t.synthesizeCore(ctx, spec, units, backend, prev)
	if err != nil {
		return nil, err
	}

	// 6. Keep the units that left the corpus, as history.
	var retired []*unit
	if prev != nil && t.KeepHistory {
		retired = prev.retire(units, now)
		report.Retired = len(retired)
	}

	// 7. Assemble the graph.
	g := assemble(chunks, sources, srcMeta, extracted, units, retired, t.Relations, report)
	nodes, edges := g.nodes, g.edges
	nodes = append(nodes, &graph.Node{Scope: scope, Kind: KindCore, Title: spec.Name, Body: core})
	if prev != nil {
		report.Changes = prev.changes(chunks, sources, units)
	}

	// 8. Write to a temp file, embed, evaluate, freeze, and move into place.
	asOf := t.KnowledgeAsOf.UTC()
	if asOf.IsZero() {
		asOf = now
	}
	changelog := []ChangelogEntry{}
	if prev != nil {
		changelog = append(changelog, prev.changelog...)
	}
	tmp := outPath + ".tmp"
	os.Remove(tmp)
	store, err := graph.Open(tmp, graph.Options{})
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*Report, error) {
		store.Close()
		os.Remove(tmp)
		return nil, err
	}
	specJSON, _ := json.Marshal(spec)
	err = errors.Join(
		store.SetFileFormat(ctx, PackApplicationID, PackFormat),
		store.Insert(ctx, nodes, edges),
		store.SetMeta(ctx, "spec", string(specJSON)),
		store.SetMeta(ctx, "trained_at", now.Format(time.RFC3339)),
		store.SetMeta(ctx, "train_model", t.TrainModel),
		store.SetMeta(ctx, "knowledge_as_of", asOf.Format(time.RFC3339)),
		store.SetMeta(ctx, "core_input", coreInput),
	)
	if err == nil && g.hasValidity {
		err = store.SetMeta(ctx, "validity", "1")
	}
	if err != nil {
		return fail(err)
	}
	if embedder != nil {
		if err := t.embed(ctx, store, embedder, nodes, g.tags, g.metas, prev, report); err != nil {
			return fail(err)
		}
		if err := errors.Join(store.SetMeta(ctx, "embed_model", t.EmbedModel), store.SetMeta(ctx, "embed_text", embedTextVersion)); err != nil {
			return fail(err)
		}
	}
	if budget != nil {
		report.SpentUSD = budget.Spent()
	}
	// Score the held-out questions on the finished graph, before freezing,
	// so the result travels inside the pack.
	if len(t.Eval) > 0 {
		p := &Persona{Spec: spec, Core: core, store: store, Citations: parser, hasValidity: g.hasValidity}
		if err := p.compile(); err != nil {
			return fail(err)
		}
		if t.Embedder != nil {
			p.Embedder, p.EmbedModel = t.Embedder, t.EmbedModel
		}
		// Strict: a pack must not be judged on a silently degraded retrieval.
		res, err := p.Evaluate(ctx, t.Eval, EvalOptions{Retrieve: RetrieveOptions{Strict: true}})
		if err != nil {
			return fail(err)
		}
		report.Eval = res.Summary()
		t.logf("eval: %d/%d questions fully covered, %.0f%% of expected facts in context", res.Passed, res.Cases, 100*res.Coverage)
		var before *EvalResult
		if prev != nil {
			before = prev.eval
		}
		if err := t.MinEval.check(res, before); err != nil {
			return fail(err)
		}
		evalJSON, _ := json.Marshal(res)
		if err := store.SetMeta(ctx, "eval", string(evalJSON)); err != nil {
			return fail(err)
		}
	}
	report.Units = len(units)
	changelog = append(changelog, ChangelogEntry{Version: spec.Version, TrainedAt: now, KnowledgeAsOf: asOf, Units: report.Units, Changes: report.Changes})
	reportJSON, _ := json.Marshal(report)
	changelogJSON, _ := json.Marshal(changelog)
	if err := errors.Join(store.SetMeta(ctx, "report", string(reportJSON)), store.SetMeta(ctx, "changelog", string(changelogJSON))); err != nil {
		return fail(err)
	}
	if err := store.Freeze(ctx); err != nil {
		os.Remove(tmp)
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		os.Remove(tmp + suffix)
	}
	prev.close() // the output may replace the previous pack
	if err := os.Rename(tmp, outPath); err != nil {
		return nil, err
	}
	t.logf("wrote %s: %d units, %d entities, %d citations", outPath, report.Units, report.Entities, report.Citations)
	return report, nil
}

// markBoilerplate finds chunks whose text recurs across sources.
func (t *Trainer) markBoilerplate(chunks []chunk, report *Report) error {
	mode := t.Boilerplate
	switch mode {
	case "":
		mode = "once"
	case "once", "skip", "keep":
	default:
		return fmt.Errorf("persona: Boilerplate must be once, skip or keep, not %q", mode)
	}
	if mode == "keep" {
		return nil
	}
	minSources := t.BoilerplateMin
	if minSources <= 0 {
		minSources = 3
	}
	type group struct {
		first   int
		members []int
		sources map[int]bool
	}
	groups := map[string]*group{}
	var order []string
	for i, c := range chunks {
		h := squashText(c.text)
		if len(h) < 40 { // too short to call boilerplate safely
			continue
		}
		g := groups[h]
		if g == nil {
			g = &group{first: i, sources: map[int]bool{}}
			groups[h] = g
			order = append(order, h)
		}
		g.members = append(g.members, i)
		g.sources[c.src] = true
	}
	for _, h := range order {
		g := groups[h]
		if len(g.sources) < minSources {
			continue
		}
		for _, i := range g.members {
			report.Boilerplate++
			if mode == "skip" {
				chunks[i].skip = true
			} else {
				chunks[i].rep = g.first
			}
		}
		if mode == "once" {
			report.Boilerplate-- // the first copy is extracted as usual
		}
		t.logf("boilerplate (%s): %q in %d sources", mode, textutil.Truncate(chunks[g.first].text, 60), len(g.sources))
	}
	return nil
}

func (t *Trainer) cachedUnits(ctx context.Context, key string) ([]rawUnit, bool, error) {
	if t.Cache == nil {
		return nil, false, nil
	}
	data, ok, err := t.Cache.Get(ctx, key)
	if err != nil || !ok {
		return nil, false, err
	}
	var units []rawUnit
	if err := json.Unmarshal(data, &units); err != nil {
		return nil, false, nil // a corrupt entry is a miss
	}
	return units, true, nil
}

// parseExtraction decodes an extraction reply. Units without a title or
// body are dropped (and counted); the domain's Validate hook rejects the
// whole reply.
func (t *Trainer) parseExtraction(reply string) ([]rawUnit, int, error) {
	obj, ok := llm.ExtractJSON(reply)
	if !ok {
		return nil, 0, errors.New("the reply contains no JSON object")
	}
	var out struct {
		Units []rawUnit `json:"units"`
	}
	if err := json.Unmarshal([]byte(obj), &out); err != nil {
		return nil, 0, fmt.Errorf("decode JSON reply: %w", err)
	}
	units := make([]rawUnit, 0, len(out.Units))
	dropped := 0
	for _, u := range out.Units {
		u.Title, u.Body = strings.TrimSpace(u.Title), strings.TrimSpace(u.Body)
		if u.Title == "" || u.Body == "" {
			dropped++
			continue
		}
		u.Kind = string(normalizeKind(u.Kind))
		if t.Validate != nil {
			pu := Unit{Kind: u.Kind, Title: u.Title, Body: u.Body, Tags: u.Tags}
			if u.Meta != nil {
				pu.Meta = *u.Meta
			}
			if err := t.Validate(&pu); err != nil {
				return nil, 0, fmt.Errorf("unit %q: %w", u.Title, err)
			}
		}
		units = append(units, u)
	}
	return units, dropped, nil
}

// reduce merges units across chunks: units that share a title, and units
// of the same kind whose bodies open with the same text, become one,
// keeping the fuller body.
func (t *Trainer) reduce(chunks []chunk, extracted [][]rawUnit, report *Report) []*unit {
	copies := map[int][]int{} // representative -> every chunk sharing its extraction
	for i, c := range chunks {
		if !c.skip {
			copies[c.rep] = append(copies[c.rep], i)
		}
	}
	var units []*unit
	byKey := map[string]*unit{}
	byOpening := map[string]*unit{}
	for ci, us := range extracted {
		if len(us) == 0 {
			continue
		}
		for _, raw := range us {
			u := &unit{rawUnit: raw}
			u.Tags = append([]string(nil), raw.Tags...)
			key := textutil.Normalize(u.Title)
			if prev, ok := byKey[key]; ok && !sameKnowledge(prev.Body, u.Body) {
				// Same title, different knowledge: "Opening hours" of two
				// places, say. Keep both, each qualified by its section, so a
				// broad corpus does not lose one to the other.
				u.Title += " (" + sectionOf(chunks[ci].title) + ")"
				key = textutil.Normalize(u.Title)
			}
			opening := u.Kind + ":" + squashText(firstRunes(u.Body, 200))
			prev, ok := byKey[key]
			if !ok {
				if prev, ok = byOpening[opening]; ok && nearDuplicate(prev.Body, u.Body) {
					report.Merged++
				} else {
					ok = false
				}
			}
			if ok {
				if len(u.Body) > len(prev.Body) {
					prev.Body, prev.Kind = u.Body, u.Kind
				}
				prev.Tags = append(prev.Tags, u.Tags...)
				if u.Meta != nil {
					if prev.Meta == nil {
						prev.Meta = &UnitMeta{}
					}
					prev.Meta.overlay(*u.Meta)
				}
				prev.chunks = append(prev.chunks, copies[ci]...)
				continue
			}
			u.chunks = append([]int(nil), copies[ci]...)
			byKey[key] = u
			byOpening[opening] = u
			units = append(units, u)
		}
	}
	return units
}

// graphParts is an assembled pack graph before it is written.
type graphParts struct {
	nodes       []*graph.Node
	edges       []graph.Edge
	tags        map[*graph.Node][]string
	metas       map[*graph.Node]UnitMeta
	hasValidity bool
}

func assemble(chunks []chunk, sources []Source, srcMeta []UnitMeta, extracted [][]rawUnit, units, retired []*unit, relations []CitationRelation, report *Report) *graphParts {
	g := &graphParts{tags: map[*graph.Node][]string{}, metas: map[*graph.Node]UnitMeta{}}
	chunkNode := make([]int, len(chunks))
	for i, c := range chunks {
		chunkNode[i] = -1
		if c.skip {
			continue
		}
		rec := chunkRecord{ID: c.id, Source: sources[c.src].Name, Units: extracted[i]}
		if rec.Units == nil {
			rec.Units = []rawUnit{}
		}
		if c.rep != i {
			rec.SameAs, rec.Units = chunks[c.rep].id, nil
		}
		m := srcMeta[c.src]
		if !m.IsZero() {
			rec.Meta = &m
		}
		data, _ := json.Marshal(rec)
		n := &graph.Node{Scope: scope, Kind: KindSource, Title: c.title, Body: c.text, Key: c.id, Meta: string(data)}
		setValidity(n, m)
		g.hasValidity = g.hasValidity || m.HasValidity()
		chunkNode[i] = len(g.nodes)
		g.nodes = append(g.nodes, n)
		g.metas[n] = m
	}
	entityIdx := map[string]int{}
	entity := func(key, title string) int {
		ei, ok := entityIdx[key]
		if !ok {
			ei = len(g.nodes)
			entityIdx[key] = ei
			g.nodes = append(g.nodes, &graph.Node{Scope: scope, Kind: graph.KindEntity, Title: title, Key: key})
		}
		return ei
	}
	tagCount := 0
	citeIdx := map[string]int{}
	cite := func(c Citation) int {
		key := c.Key()
		if _, ok := citeIdx[key]; !ok {
			citeIdx[key] = entity(key, c.String())
		}
		return citeIdx[key]
	}
	link := func(from, to []Citation, rel string) {
		for _, a := range from {
			for _, b := range to {
				if a.Key() != "" && b.Key() != "" && a.Key() != b.Key() && (a.Article == "") == (b.Article == "") {
					g.edges = append(g.edges, graph.Edge{Src: graph.Ref(cite(a)), Dst: graph.Ref(cite(b)), Rel: rel})
				}
			}
		}
	}
	add := func(u *unit) {
		ui := len(g.nodes)
		data := ""
		if !u.meta.IsZero() {
			b, _ := json.Marshal(u.meta)
			data = string(b)
		}
		n := &graph.Node{Scope: scope, Kind: graph.Kind(u.Kind), Title: u.Title, Body: u.Body, Key: textutil.Normalize(u.Title), Meta: data}
		setValidity(n, u.meta)
		g.hasValidity = g.hasValidity || u.meta.HasValidity()
		g.nodes = append(g.nodes, n)
		g.metas[n] = u.meta
		report.ByKind[u.Kind]++
		if u.meta.Status != "" {
			if report.ByStatus == nil {
				report.ByStatus = map[string]int{}
			}
			report.ByStatus[u.meta.Status]++
		}
		for _, ci := range u.chunks {
			if chunkNode[ci] >= 0 {
				g.edges = append(g.edges, graph.Edge{Src: graph.Ref(ui), Dst: graph.Ref(chunkNode[ci]), Rel: graph.RelSource})
			}
		}
		seenTag := map[string]bool{}
		for _, tag := range u.Tags {
			key := textutil.Normalize(tag)
			if key == "" || seenTag[key] {
				continue
			}
			seenTag[key] = true
			if _, ok := entityIdx[key]; !ok {
				tagCount++
			}
			g.edges = append(g.edges, graph.Edge{Src: graph.Ref(ui), Dst: graph.Ref(entity(key, strings.TrimSpace(tag))), Rel: graph.RelMentions})
			g.tags[n] = append(g.tags[n], strings.TrimSpace(tag))
		}
		for _, c := range u.meta.Citations {
			if c.Key() != "" {
				g.edges = append(g.edges, graph.Edge{Src: graph.Ref(ui), Dst: graph.Ref(cite(c)), Rel: graph.RelCites})
			}
		}
		link(u.meta.Replaces, u.meta.Citations, RelReplacedBy)
		link(u.meta.Citations, u.meta.ReplacedBy, RelReplacedBy)
	}
	for _, u := range units {
		add(u)
	}
	for _, u := range retired {
		add(u)
	}
	for _, r := range relations {
		rel := r.Rel
		if rel == "" {
			rel = RelReplacedBy
		}
		if r.From.Key() != "" && r.To.Key() != "" {
			g.edges = append(g.edges, graph.Edge{Src: graph.Ref(cite(r.From)), Dst: graph.Ref(cite(r.To)), Rel: rel})
		}
	}
	report.Entities = tagCount
	report.Citations = len(citeIdx)
	return g
}

// setValidity mirrors a unit's dates on its node, where the graph's own
// bitemporal columns record them.
func setValidity(n *graph.Node, m UnitMeta) {
	if m.ValidFrom != nil {
		n.ValidAt = *m.ValidFrom
	}
	if u := m.Until(); u != nil {
		n.InvalidAt = *u
	}
}

// sameKnowledge reports whether two unit bodies filed under one title say
// the same thing: at least half the keywords of the shorter one occur in
// the other.
func sameKnowledge(a, b string) bool {
	ka, kb := textutil.Keywords(a), textutil.Keywords(b)
	if len(ka) > len(kb) {
		ka, kb = kb, ka
	}
	if len(ka) == 0 {
		return true
	}
	in := make(map[string]bool, len(kb))
	for _, w := range kb {
		in[w] = true
	}
	shared := 0
	for _, w := range ka {
		if in[w] {
			shared++
		}
	}
	return 2*shared >= len(ka)
}

// nearDuplicate reports whether two bodies say the same thing in nearly
// the same words: at least 80% of their keywords are shared (Jaccard).
// Two provisions that open alike but differ in substance stay apart.
func nearDuplicate(a, b string) bool {
	ka, kb := textutil.Keywords(a), textutil.Keywords(b)
	if len(ka) == 0 || len(kb) == 0 {
		return false
	}
	in := make(map[string]bool, len(ka))
	for _, w := range ka {
		in[w] = true
	}
	shared := 0
	for _, w := range kb {
		if in[w] {
			shared++
		}
	}
	return float64(shared) >= 0.8*float64(len(ka)+len(kb)-shared)
}

// sectionOf is the most specific part of a chunk title ("doc > A > B" -> "B").
func sectionOf(chunkTitle string) string {
	if i := strings.LastIndex(chunkTitle, " > "); i >= 0 {
		return chunkTitle[i+3:]
	}
	return chunkTitle
}

// embedText is what represents a node in vector space: title and body,
// and for a unit its tags and the provisions it cites, which carry the
// terms a query is likely to use.
func embedText(n *graph.Node, tags []string, m UnitMeta) string {
	s := n.Title + "\n" + n.Body
	if n.Kind != KindSource {
		if len(tags) > 0 {
			s += "\n" + strings.Join(tags, ", ")
		}
		if len(m.Citations) > 0 {
			s += "\n" + strings.Join(citationLabels(m.Citations), "; ")
		}
	}
	return textutil.Truncate(s, 6000)
}

// embedTextV1 is the formula of packs written before embed_text was recorded.
func embedTextV1(n *graph.Node) string { return textutil.Truncate(n.Title+"\n"+n.Body, 6000) }

// normalizeKind maps a model-supplied kind to a known one; anything
// unrecognized is filed as reference information.
func normalizeKind(k string) graph.Kind {
	k = strings.ToLower(strings.TrimSpace(k))
	for _, known := range UnitKinds {
		if k == string(known) {
			return known
		}
	}
	return KindReference
}

// synthesizeCore writes the identity core through the backend. The job's
// input is hashed, so an unchanged brief and unchanged principles reuse
// the previous pack's core (or the cached reply) without a call.
func (t *Trainer) synthesizeCore(ctx context.Context, spec Spec, units []*unit, backend Backend, prev *previousPack) (core, inputHash string, err error) {
	var b strings.Builder
	fmt.Fprintf(&b, "PERSONA BRIEF\nName: %s\nRole: %s\nDescription: %s\nTone: %s\n", spec.Name, spec.Role, spec.Description, spec.Tone)
	if len(spec.Expertise) > 0 {
		fmt.Fprintf(&b, "Expertise: %s\n", strings.Join(spec.Expertise, "; "))
	}
	if spec.Language != "" {
		fmt.Fprintf(&b, "Write the core in: %s\n", spec.Language)
	}
	b.WriteString("\nEXTRACTED PRINCIPLES AND RULES\n")
	budget := 3000 // tokens of material shown to the synthesizer
	for _, kind := range []graph.Kind{KindPrinciple, KindRule} {
		for _, u := range units {
			if u.Kind != string(kind) {
				continue
			}
			line := fmt.Sprintf("- [%s] %s: %s\n", u.Kind, u.Title, textutil.Truncate(u.Body, 300))
			if budget -= textutil.EstimateTokens(line); budget < 0 {
				break
			}
			b.WriteString(line)
		}
	}
	input := b.String()
	inputHash = hashOf(corePrompt, input, t.TrainModel)
	if prev != nil && prev.coreInput == inputHash && prev.core != "" {
		return prev.core, inputHash, nil
	}
	cacheKey := "core:" + inputHash
	var reply string
	if t.Cache != nil {
		if data, ok, err := t.Cache.Get(ctx, cacheKey); err != nil {
			return "", "", err
		} else if ok {
			reply = string(data)
		}
	}
	if reply == "" {
		job := Job{ID: "core-" + inputHash[:12], Kind: JobCore, Title: "identity core", System: corePrompt, User: input, Temperature: 0.2}
		err := backend.Run(ctx, []Job{job}, func(id, r string) error {
			if err := ValidateReply(JobCore, r); err != nil {
				return err
			}
			reply = r
			return nil
		})
		if errors.Is(err, ErrPending) {
			return "", "", err
		}
		if err != nil {
			return "", "", fmt.Errorf("persona: synthesize core: %w", err)
		}
		if t.Cache != nil {
			if err := t.Cache.Put(ctx, cacheKey, []byte(reply)); err != nil {
				return "", "", err
			}
		}
	}
	obj, _ := llm.ExtractJSON(reply)
	var out struct {
		Identity   string   `json:"identity"`
		Principles []string `json:"principles"`
		Style      string   `json:"style"`
	}
	if err := json.Unmarshal([]byte(obj), &out); err != nil {
		return "", "", fmt.Errorf("persona: synthesize core: %w", err)
	}
	if strings.TrimSpace(out.Identity) == "" {
		return "", "", errors.New("persona: synthesize core: model returned no identity")
	}

	var c strings.Builder
	c.WriteString(strings.TrimSpace(out.Identity))
	if len(spec.Expertise) > 0 {
		c.WriteString("\n\nAreas you cover: " + strings.Join(spec.Expertise, "; ") + ". Anything outside them is out of scope; say so.")
	}
	if len(out.Principles) > 0 {
		c.WriteString("\n\nOperating principles:\n")
		for _, p := range out.Principles {
			c.WriteString("- " + strings.TrimSpace(p) + "\n")
		}
	}
	if s := strings.TrimSpace(out.Style); s != "" {
		c.WriteString("\nStyle: " + s + "\n")
	}
	if len(spec.Boundaries) > 0 {
		c.WriteString("\nBoundaries (never cross these):\n")
		for _, x := range spec.Boundaries {
			c.WriteString("- " + x + "\n")
		}
	}
	return strings.TrimSpace(c.String()), inputHash, nil
}

// sortedKeys returns the keys of a set, sorted.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
