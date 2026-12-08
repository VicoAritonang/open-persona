package persona

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.vicoworks.com/open-persona/graph"
	"go.vicoworks.com/open-persona/internal/textutil"
	"go.vicoworks.com/open-persona/llm"
	"go.vicoworks.com/open-persona/recall"
)

// Persona is a trained pack opened for serving. It never writes: the file
// is opened read-only, so runtime traffic cannot alter the persona.
type Persona struct {
	Spec Spec
	Core string // identity block, part of every prompt
	// EmbedModel is the "provider:model" the pack was embedded with, or ""
	// if it has no vectors. Set Embedder to a client for that model to turn
	// on semantic retrieval.
	EmbedModel string
	// Embedder embeds queries. Optional; without it retrieval is lexical + graph.
	Embedder llm.Embedder
	// Citations finds references to provisions in queries, so a query
	// naming one ("Pasal 378 KUHP") reaches the units that cite it and
	// their replacements. Default: the spec's citation patterns. Set it
	// when the pack was trained with a Go CitationParser.
	Citations CitationParser

	store       *graph.Store
	format      int32
	path        string
	rules       []rankRule    // compiled Spec.Retrieve.Rules
	synonyms    []synonymRule // compiled Spec.Retrieve.Synonyms
	hasValidity bool          // some node carries validity dates
}

// Path is the pack file this persona was opened from.
func (p *Persona) Path() string { return p.path }

// Open loads a pack produced by Trainer.Train.
func Open(path string) (*Persona, error) {
	store, err := graph.Open(path, graph.Options{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	p := &Persona{store: store, path: path}
	appID, format, err := store.FileFormat(ctx)
	switch {
	case err != nil:
		store.Close()
		return nil, fmt.Errorf("persona: %s is not a persona pack: %w", path, err)
	case appID != PackApplicationID && appID != 0:
		store.Close()
		return nil, fmt.Errorf("persona: %s is not a persona pack (application id %#x)", path, appID)
	case format > PackFormat:
		store.Close()
		return nil, fmt.Errorf("persona: %s has pack format %d; this build reads up to %d, upgrade openpersona", path, format, PackFormat)
	}
	p.format = format
	specJSON, err := store.GetMeta(ctx, "spec")
	if err != nil || specJSON == "" {
		store.Close()
		return nil, fmt.Errorf("persona: %s is not a persona pack", path)
	}
	if err := json.Unmarshal([]byte(specJSON), &p.Spec); err != nil {
		store.Close()
		return nil, fmt.Errorf("persona: %s: bad spec: %w", path, err)
	}
	if p.Spec.ID == "" { // packs from before IDs existed
		p.Spec.ID = Slug(p.Spec.Name)
	}
	if err := p.compile(); err != nil {
		store.Close()
		return nil, fmt.Errorf("persona: %s: %w", path, err)
	}
	cores, err := store.List(ctx, scope, KindCore, 1)
	if err != nil || len(cores) == 0 {
		store.Close()
		return nil, fmt.Errorf("persona: %s has no core", path)
	}
	p.Core = cores[0].Body
	p.EmbedModel, _ = store.GetMeta(ctx, "embed_model")
	v, _ := store.GetMeta(ctx, "validity")
	p.hasValidity = v == "1"
	return p, nil
}

// compile prepares the spec's retrieval policy: rank rules, synonyms and
// citation patterns.
func (p *Persona) compile() error {
	var err error
	if r := p.Spec.Retrieve; r != nil {
		if p.rules, err = compileRules(r.Rules); err != nil {
			return err
		}
		if p.synonyms, err = compileSynonyms(r.Synonyms); err != nil {
			return err
		}
	}
	if p.Citations == nil && len(p.Spec.Citations) > 0 {
		if p.Citations, err = NewPatternParser(p.Spec.Citations); err != nil {
			return err
		}
	}
	return nil
}

// Close releases the pack.
func (p *Persona) Close() error { return p.store.Close() }

// Stats returns the number of nodes per kind in the pack.
func (p *Persona) Stats(ctx context.Context) (map[graph.Kind]int, error) {
	return p.store.Count(ctx, scope)
}

// Validity modes (RetrieveDefaults.Validity, RetrieveOptions.Validity).
const (
	ValidityDemote = "demote"
	ValidityFilter = "filter"
	ValidityOff    = "off"
)

// RetrieveOptions tunes retrieval. The zero value is a good default.
type RetrieveOptions struct {
	Units    int        // knowledge units to retrieve (default: the pack's spec, else 8)
	Sources  int        // verbatim source excerpts to add (default: the pack's spec, else 2; -1 for none)
	Reranker llm.Client // optional LLM rerank (one extra call)
	NoRules  bool       // ignore the pack's rank rules (Spec.Retrieve.Rules), e.g. to compare
	// AsOf is the date validity is judged at (default: now). Ask about the
	// law of 2024 with AsOf in 2024.
	AsOf time.Time
	// Validity overrides the pack's validity mode: "demote", "filter" or "off".
	Validity string
	// Strict makes a failing optional channel (semantic search, when the
	// embedding call fails) an error instead of a warning.
	Strict bool
	// Siblings overrides the pack's sibling budget; -1 for none.
	Siblings int
}

func (o *RetrieveOptions) defaults(d *RetrieveDefaults) {
	if d != nil {
		if o.Units <= 0 {
			o.Units = d.Units
		}
		if o.Sources == 0 {
			o.Sources = d.Sources
		}
		if o.Validity == "" {
			o.Validity = d.Validity
		}
		if o.Siblings == 0 {
			o.Siblings = d.Siblings
		}
	}
	if o.Units <= 0 {
		o.Units = 8
	}
	if o.Sources == 0 {
		o.Sources = 2
	} else if o.Sources < 0 {
		o.Sources = 0
	}
	if o.Siblings < 0 {
		o.Siblings = 0
	}
	if o.Validity == "" {
		o.Validity = ValidityDemote
	}
	if o.AsOf.IsZero() {
		o.AsOf = time.Now()
	}
}

// Knowledge is the slice of the persona relevant to one query.
type Knowledge struct {
	Units   []recall.Item // compiled knowledge, most relevant first
	Sources []recall.Item // verbatim excerpts of the training material
	// Warnings name the optional retrieval channels that failed (semantic
	// search with a bad key, say): the result is lexical and graph only.
	Warnings []string
	// AsOf is the date validity was judged at.
	AsOf time.Time

	meta   map[int64]UnitMeta
	labels map[string]string
}

// Empty reports whether nothing was retrieved.
func (k *Knowledge) Empty() bool { return k == nil || (len(k.Units) == 0 && len(k.Sources) == 0) }

// Meta returns the metadata of a retrieved item, with the replacements
// the graph knows for the provisions it cites.
func (k *Knowledge) Meta(it recall.Item) UnitMeta {
	if m, ok := k.meta[it.Node.ID]; ok {
		return m
	}
	return unitMeta(it.Node)
}

var defaultLabels = map[string]string{
	"in_force_from":      "in force from",
	"not_in_force_since": "not in force since",
	"replaced_by":        "replaced by",
	"note": "Knowledge marked as not in force is kept as history: apply the knowledge in force " +
		"(such as the replacement the marker names) unless the question is about that earlier time.",
}

func (k *Knowledge) label(key string) string {
	if v := k.labels[key]; v != "" {
		return v
	}
	return defaultLabels[key]
}

// marker is the status of an item at k.AsOf, such as "[repealed; not in
// force since 2026-01-02; replaced by: Article 492 Law 1/2023]", or "".
func (k *Knowledge) marker(it recall.Item) (string, bool) {
	m := k.Meta(it)
	asOf := k.AsOf
	if asOf.IsZero() {
		asOf = time.Now()
	}
	var parts []string
	if m.Status != "" {
		parts = append(parts, m.Status)
	}
	stale := false
	switch m.ValidAt(asOf) {
	case NoLonger:
		parts = append(parts, k.label("not_in_force_since")+" "+m.Until().Format("2006-01-02"))
		stale = true
	case NotYet:
		parts = append(parts, k.label("in_force_from")+" "+m.ValidFrom.Format("2006-01-02"))
		stale = true
	}
	if len(m.ReplacedBy) > 0 {
		parts = append(parts, k.label("replaced_by")+": "+strings.Join(citationLabels(m.ReplacedBy), "; "))
	}
	if len(parts) == 0 {
		return "", false
	}
	return "[" + strings.Join(parts, "; ") + "]", stale
}

// Text renders the retrieved units and excerpts as plain text, the form
// they take inside the system prompt. It suits a tool result returned to an
// agent's model. A unit with metadata carries its status after its kind:
// "[rule][not in force since 2026-01-02; replaced by: ...] Title".
func (k *Knowledge) Text() string {
	if k.Empty() {
		return ""
	}
	var b strings.Builder
	stale := false
	for _, it := range k.Units {
		mark, s := k.marker(it)
		stale = stale || s
		fmt.Fprintf(&b, "\n[%s]%s %s\n%s\n", it.Node.Kind, mark, it.Node.Title, it.Node.Body)
	}
	for _, it := range k.Sources {
		mark, s := k.marker(it)
		stale = stale || s
		fmt.Fprintf(&b, "\n[source excerpt]%s %s\n%s\n", mark, it.Node.Title, textutil.Truncate(it.Node.Body, 2400))
	}
	if stale {
		b.WriteString("\n(" + k.label("note") + ")\n")
	}
	return b.String()
}

// SynonymRule adds terms to the lexical search when a query matches: a
// query about "rumah KPR dilelang" also searches "hak tanggungan". Match
// is a Go regular expression over the query. The vector channel is left
// alone, since embeddings already match by meaning.
type SynonymRule struct {
	Name  string `json:"name,omitempty"`
	Match string `json:"match"`
	Add   string `json:"add"`
}

type synonymRule struct {
	match *regexp.Regexp
	add   string
}

func compileSynonyms(rules []SynonymRule) ([]synonymRule, error) {
	out := make([]synonymRule, 0, len(rules))
	for i, r := range rules {
		name := r.Name
		if name == "" {
			name = fmt.Sprintf("#%d", i+1)
		}
		if r.Match == "" || strings.TrimSpace(r.Add) == "" {
			return nil, fmt.Errorf("persona: synonym rule %s: match and add are required", name)
		}
		re, err := regexp.Compile(r.Match)
		if err != nil {
			return nil, fmt.Errorf("persona: synonym rule %s: %w", name, err)
		}
		out = append(out, synonymRule{re, strings.TrimSpace(r.Add)})
	}
	return out, nil
}

// expand appends the terms of the synonym rules the query matches.
func (p *Persona) expand(query string) string {
	for _, r := range p.synonyms {
		if r.match.MatchString(query) {
			query += " " + r.add
		}
	}
	return query
}

// Retrieve finds the knowledge relevant to query. It makes no LLM call
// unless a reranker is set.
func (p *Persona) Retrieve(ctx context.Context, query string, opt RetrieveOptions) (*Knowledge, error) {
	opt.defaults(p.Spec.Retrieve)
	switch opt.Validity {
	case ValidityDemote, ValidityFilter, ValidityOff:
	default:
		return nil, fmt.Errorf("persona: validity must be demote, filter or off, not %q", opt.Validity)
	}
	dated := p.hasValidity && opt.Validity != ValidityOff
	// With rank rules or dated knowledge, every channel fetches a wider
	// pool so a rule can promote an item from below the cut, and filtering
	// cannot empty the budget.
	rules, pool := p.rules, 1
	if opt.NoRules {
		rules = nil
	}
	if len(rules) > 0 || dated {
		pool = defaultPool
		if d := p.Spec.Retrieve; d != nil && d.Pool > 0 {
			pool = d.Pool
		}
	}
	units, sources := opt.Units*pool, opt.Sources*pool
	lexical := p.expand(query)
	// Knowledge that no longer applies is still knowledge (a question can
	// be about the old law), so every channel sees it; validity is judged
	// below, at the query's date.
	all := graph.SearchOptions{IncludeInvalid: true}
	search := func(limit int, titleWeight float64) graph.SearchOptions {
		o := all
		o.Limit, o.TitleWeight = limit, titleWeight
		return o
	}
	channels := []recall.Channel{
		// Titles are short and specific, so a title match counts for more.
		{Name: "units", Weight: 1, Run: recall.Text(p.store, scope, UnitKinds, lexical, search(units*3, 3))},
		{Name: "graph", Weight: 0.6, Run: recall.ViaEntitiesRels(p.store, scope, lexical, 5, units, true, []string{graph.RelMentions, graph.RelCites})},
	}
	if p.Citations != nil {
		if cites := p.Citations.Parse(query); len(cites) > 0 {
			channels = append(channels, recall.Channel{Name: "citations", Weight: 1.2, Run: p.citationChannel(cites, units)})
		}
	}
	if opt.Sources > 0 {
		channels = append(channels, recall.Channel{Name: "sources", Weight: 1,
			Run: recall.Text(p.store, scope, []graph.Kind{KindSource}, lexical, search(sources*2, 0))})
	}
	vector := p.Embedder != nil && p.EmbedModel != ""
	if vector {
		kinds := UnitKinds
		if opt.Sources > 0 {
			kinds = append(append([]graph.Kind{}, UnitKinds...), KindSource)
		}
		channels = append(channels, recall.Channel{Name: "vector", Weight: 1, Optional: true,
			Run: recall.Vector(p.store, p.Embedder, nil, scope, kinds, query, search(units*3, 0))})
	}
	// A request with several parts ("I live in Stockholm. I have a meeting
	// in Kariya on 12 March. Then three days in Kyoto.") gets a channel per
	// part, so the strongest part does not crowd the others out of the budget.
	for i, f := range facets(query) {
		channels = append(channels, recall.Channel{Name: fmt.Sprintf("facet%d", i), Weight: 0.5,
			Run: recall.Text(p.store, scope, UnitKinds, p.expand(f), search(units, 3))})
		if vector {
			channels = append(channels, recall.Channel{Name: fmt.Sprintf("facet%d-vector", i), Weight: 0.5, Optional: true,
				Run: recall.Vector(p.store, p.Embedder, nil, scope, UnitKinds, f, search(units, 0))})
		}
	}
	items, warnings, err := recall.FuseWarn(ctx, channels)
	if err != nil {
		return nil, err
	}
	if opt.Strict && len(warnings) > 0 {
		return nil, fmt.Errorf("persona: retrieval degraded (strict): %s", strings.Join(warnings, "; "))
	}
	metas := map[int64]UnitMeta{}
	metaOf := func(n *graph.Node) UnitMeta {
		m, ok := metas[n.ID]
		if !ok {
			m = unitMeta(n)
			metas[n.ID] = m
		}
		return m
	}
	if dated {
		items = applyValidity(items, opt.AsOf, opt.Validity, p.demote(), metaOf)
	}
	if len(rules) > 0 {
		items = applyRules(rules, query, items, metaOf, opt.AsOf)
	}
	if p.Citations != nil || p.hasCitations(items, metaOf) {
		if items, err = p.addReplacements(ctx, items, opt, metaOf); err != nil {
			return nil, err
		}
	}
	k := &Knowledge{Warnings: warnings, AsOf: opt.AsOf}
	if d := p.Spec.Retrieve; d != nil {
		k.labels = d.Labels
	}
	for _, it := range items {
		if it.Node.Kind == KindSource {
			if len(k.Sources) < opt.Sources {
				k.Sources = append(k.Sources, it)
			}
		} else if len(k.Units) < opt.Units*2 {
			k.Units = append(k.Units, it)
		}
	}
	if opt.Reranker != nil {
		if reranked, err := recall.Rerank(ctx, opt.Reranker, query, k.Units); err == nil {
			k.Units = reranked
		}
	}
	if len(k.Units) > opt.Units {
		k.Units = k.Units[:opt.Units]
	}
	if opt.Siblings > 0 {
		if k.Units, err = p.addSiblings(ctx, k.Units, opt, metaOf); err != nil {
			return nil, err
		}
	}
	if k.meta, err = p.enrich(ctx, append(append([]recall.Item{}, k.Units...), k.Sources...), metaOf); err != nil {
		return nil, err
	}
	return k, nil
}

func (p *Persona) demote() float64 {
	if d := p.Spec.Retrieve; d != nil && d.Demote > 0 {
		return d.Demote
	}
	return 0.25
}

// applyValidity drops ("filter") or demotes the items that do not apply at
// asOf, and reorders. In demote mode a unit citing a provision the query
// names is left alone: the user asked about it, so it stays, marked as not
// in force, with its replacement next to it.
func applyValidity(items []recall.Item, asOf time.Time, mode string, factor float64, metaOf func(*graph.Node) UnitMeta) []recall.Item {
	out := make([]recall.Item, 0, len(items))
	for _, it := range items {
		if metaOf(it.Node).ValidAt(asOf) != InForce {
			if mode == ValidityFilter {
				continue
			}
			if !slices.Contains(it.Channels, "citations") {
				it.Score *= factor
			}
		}
		out = append(out, it)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	return out
}

func (p *Persona) hasCitations(items []recall.Item, metaOf func(*graph.Node) UnitMeta) bool {
	for _, it := range items {
		if len(metaOf(it.Node).Citations) > 0 {
			return true
		}
	}
	return false
}

// citationChannel finds the units that cite the provisions a query names,
// then the units citing what replaced them.
func (p *Persona) citationChannel(cites []Citation, limit int) func(context.Context) ([]graph.Hit, error) {
	return func(ctx context.Context) ([]graph.Hit, error) {
		keys := make([]string, 0, len(cites))
		for _, c := range cites {
			keys = append(keys, c.Key())
		}
		ents, err := p.store.Lookup(ctx, scope, graph.KindEntity, keys)
		if err != nil || len(ents) == 0 {
			return nil, err
		}
		ids := nodeIDs(ents)
		direct, err := p.store.Incoming(ctx, ids, graph.RelCites, limit)
		if err != nil {
			return nil, err
		}
		repl, err := p.store.Outgoing(ctx, ids, RelReplacedBy, 10)
		if err != nil {
			return nil, err
		}
		var successors []graph.Link
		if len(repl) > 0 {
			rids := make([]int64, len(repl))
			for i, l := range repl {
				rids[i] = l.Node.ID
			}
			if successors, err = p.store.Incoming(ctx, rids, graph.RelCites, limit); err != nil {
				return nil, err
			}
		}
		var hits []graph.Hit
		seen := map[int64]bool{}
		for _, l := range append(direct, successors...) {
			if !seen[l.Node.ID] && l.Node.Kind != KindSource {
				seen[l.Node.ID] = true
				hits = append(hits, graph.Hit{Node: l.Node, Score: 1 / float64(len(hits)+1)})
			}
		}
		return hits, nil
	}
}

func nodeIDs(nodes []*graph.Node) []int64 {
	ids := make([]int64, len(nodes))
	for i, n := range nodes {
		ids[i] = n.ID
	}
	return ids
}

// maxReplacements caps the units addReplacements adds to one result.
const maxReplacements = 3

// addReplacements follows the replacement relations of what the top units
// cite: when a unit cites only provisions that were replaced, a unit
// citing the replacement goes right after it, so a model reading the old
// rule also sees the new one.
func (p *Persona) addReplacements(ctx context.Context, items []recall.Item, opt RetrieveOptions, metaOf func(*graph.Node) UnitMeta) ([]recall.Item, error) {
	top := 0
	keys := map[string]bool{}
	for i := 0; i < len(items) && top < opt.Units; i++ {
		if items[i].Node.Kind == KindSource {
			continue
		}
		top++
		for _, c := range citedProvisions(metaOf(items[i].Node)) {
			keys[c.Key()] = true
		}
	}
	if len(keys) == 0 {
		return items, nil
	}
	ents, err := p.store.Lookup(ctx, scope, graph.KindEntity, sortedKeys(keys))
	if err != nil || len(ents) == 0 {
		return items, err
	}
	keyOf := map[int64]string{}
	for _, e := range ents {
		keyOf[e.ID] = e.Key
	}
	repl, err := p.store.Outgoing(ctx, nodeIDs(ents), RelReplacedBy, 10)
	if err != nil || len(repl) == 0 {
		return items, err
	}
	successorsOf := map[string][]int64{} // replaced key -> replacement entities
	var rids []int64
	for _, l := range repl {
		successorsOf[keyOf[l.From]] = append(successorsOf[keyOf[l.From]], l.Node.ID)
		rids = append(rids, l.Node.ID)
	}
	citing, err := p.store.Incoming(ctx, rids, graph.RelCites, 10)
	if err != nil {
		return items, err
	}
	unitsOf := map[int64][]*graph.Node{} // replacement entity -> units citing it
	for _, l := range citing {
		if l.Node.Kind != KindSource {
			unitsOf[l.From] = append(unitsOf[l.From], l.Node)
		}
	}
	present := map[int64]int{}
	for i, it := range items {
		present[it.Node.ID] = i
	}
	out := make([]recall.Item, 0, len(items)+maxReplacements)
	added, top := 0, 0
	used := map[int64]bool{}
	for _, it := range items {
		if used[it.Node.ID] {
			continue
		}
		used[it.Node.ID] = true
		out = append(out, it)
		if it.Node.Kind == KindSource || top >= opt.Units || added >= maxReplacements {
			continue
		}
		top++
		cites := citedProvisions(metaOf(it.Node))
		if len(cites) == 0 {
			continue
		}
		var candidates []*graph.Node
		for _, c := range cites {
			succ := successorsOf[c.Key()]
			if len(succ) == 0 {
				candidates = nil // cites something still current
				break
			}
			for _, s := range succ {
				candidates = append(candidates, unitsOf[s]...)
			}
		}
		// The best replacement: one already retrieved (highest first), else
		// the first that applies at the query's date.
		var pick *graph.Node
		best := -1
		for _, n := range candidates {
			if used[n.ID] || (opt.Validity != ValidityOff && metaOf(n).ValidAt(opt.AsOf) != InForce) {
				continue
			}
			if i, ok := present[n.ID]; ok && (best < 0 || i < best) {
				pick, best = n, i
			} else if pick == nil {
				pick = n
			}
		}
		if pick != nil {
			used[pick.ID] = true
			out = append(out, recall.Item{Node: pick, Score: it.Score * 0.999, Channels: []string{"replacement"}})
			added++
		}
	}
	return out, nil
}

// citedProvisions are the citations of a unit that point at a provision
// (article level) or, when it has none, at a whole document.
func citedProvisions(m UnitMeta) []Citation {
	var articles, docs []Citation
	for _, c := range m.Citations {
		if c.Key() == "" {
			continue
		}
		if c.Article != "" {
			articles = append(articles, c)
		} else {
			docs = append(docs, c)
		}
	}
	if len(articles) > 0 {
		return articles
	}
	return docs
}

// siblingWindow is how far apart two article numbers of one document may
// be for their units to count as siblings.
const siblingWindow = 5

// addSiblings adds, after each of the top units, related units the query
// may not have matched: units from the same source passage, then units
// citing neighbouring articles of the same document (the next elements of
// an offence, say). At most opt.Siblings are added, two per anchor.
func (p *Persona) addSiblings(ctx context.Context, units []recall.Item, opt RetrieveOptions, metaOf func(*graph.Node) UnitMeta) ([]recall.Item, error) {
	used := map[int64]bool{}
	for _, it := range units {
		used[it.Node.ID] = true
	}
	out := make([]recall.Item, 0, len(units)+opt.Siblings)
	added := 0
	for _, anchor := range units {
		out = append(out, anchor)
		if added >= opt.Siblings {
			continue
		}
		cands, err := p.siblingsOf(ctx, anchor.Node, metaOf)
		if err != nil {
			return nil, err
		}
		inForce := metaOf(anchor.Node).ValidAt(opt.AsOf) == InForce
		per := 0
		for _, n := range cands {
			if added >= opt.Siblings || per >= 2 {
				break
			}
			if used[n.ID] || (opt.Validity != ValidityOff && inForce && metaOf(n).ValidAt(opt.AsOf) != InForce) {
				continue
			}
			used[n.ID] = true
			out = append(out, recall.Item{Node: n, Score: anchor.Score * 0.5, Channels: []string{"sibling"}})
			added++
			per++
		}
	}
	return out, nil
}

func (p *Persona) siblingsOf(ctx context.Context, n *graph.Node, metaOf func(*graph.Node) UnitMeta) ([]*graph.Node, error) {
	var out []*graph.Node
	chunks, err := p.store.Outgoing(ctx, []int64{n.ID}, graph.RelSource, 5)
	if err != nil {
		return nil, err
	}
	if len(chunks) > 0 {
		ids := make([]int64, len(chunks))
		for i, l := range chunks {
			ids[i] = l.Node.ID
		}
		same, err := p.store.Incoming(ctx, ids, graph.RelSource, 20)
		if err != nil {
			return nil, err
		}
		for _, l := range same {
			if l.Node.ID != n.ID {
				out = append(out, l.Node)
			}
		}
	}
	// Neighbouring articles, nearest first.
	type near struct {
		key  string
		dist int
	}
	var nears []near
	for _, c := range metaOf(n).Citations {
		num, err := strconv.Atoi(leadingDigits(c.Article))
		if err != nil {
			continue
		}
		for d := 1; d <= siblingWindow; d++ {
			for _, a := range []int{num - d, num + d} {
				if a > 0 {
					nears = append(nears, near{Citation{Doc: c.Doc, Article: strconv.Itoa(a)}.Key(), d})
				}
			}
		}
	}
	if len(nears) == 0 {
		return out, nil
	}
	keys := make([]string, len(nears))
	dist := map[string]int{}
	for i, x := range nears {
		keys[i] = x.key
		if d, ok := dist[x.key]; !ok || x.dist < d {
			dist[x.key] = x.dist
		}
	}
	ents, err := p.store.Lookup(ctx, scope, graph.KindEntity, keys)
	if err != nil || len(ents) == 0 {
		return out, err
	}
	sort.SliceStable(ents, func(i, j int) bool { return dist[ents[i].Key] < dist[ents[j].Key] })
	order := map[int64]int{}
	for i, e := range ents {
		order[e.ID] = i
	}
	links, err := p.store.Incoming(ctx, nodeIDs(ents), graph.RelCites, 3)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(links, func(i, j int) bool { return order[links[i].From] < order[links[j].From] })
	for _, l := range links {
		if l.Node.ID != n.ID && l.Node.Kind != KindSource {
			out = append(out, l.Node)
		}
	}
	return out, nil
}

func leadingDigits(s string) string {
	s = strings.TrimSpace(s)
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}

// enrich returns the metadata of the items, with ReplacedBy extended by
// the replacement relations of the provisions each cites.
func (p *Persona) enrich(ctx context.Context, items []recall.Item, metaOf func(*graph.Node) UnitMeta) (map[int64]UnitMeta, error) {
	out := make(map[int64]UnitMeta, len(items))
	keys := map[string]bool{}
	for _, it := range items {
		m := metaOf(it.Node)
		out[it.Node.ID] = m
		for _, c := range citedProvisions(m) {
			keys[c.Key()] = true
		}
	}
	if len(keys) == 0 {
		return out, nil
	}
	ents, err := p.store.Lookup(ctx, scope, graph.KindEntity, sortedKeys(keys))
	if err != nil || len(ents) == 0 {
		return out, err
	}
	keyOf := map[int64]string{}
	for _, e := range ents {
		keyOf[e.ID] = e.Key
	}
	repl, err := p.store.Outgoing(ctx, nodeIDs(ents), RelReplacedBy, 10)
	if err != nil {
		return out, err
	}
	succ := map[string][]Citation{}
	for _, l := range repl {
		succ[keyOf[l.From]] = append(succ[keyOf[l.From]], Citation{Label: l.Node.Title, Doc: l.Node.Title})
	}
	for id, m := range out {
		have := setOf(citationLabels(m.ReplacedBy))
		var add []Citation
		for _, c := range citedProvisions(m) {
			for _, s := range succ[c.Key()] {
				if !have[s.String()] {
					have[s.String()] = true
					add = append(add, s)
				}
			}
		}
		if len(add) > 0 {
			m = m.clone()
			m.ReplacedBy = mergeCitations(m.ReplacedBy, add)
			out[id] = m
		}
	}
	return out, nil
}

// maxFacets caps the extra channels (and, with embeddings, the extra
// embedding calls) one query can add.
const maxFacets = 4

// facets splits a multi-part query into its sentences. It returns nil for a
// single-part query, which the whole-query channels already cover. A
// sentence needs three keywords to count, and a dot only ends a sentence
// before a space, so "Rp 20.000.000" stays whole.
func facets(query string) []string {
	var parts []string
	start := 0
	for i, r := range query {
		end := r == '\n' || r == '?' || r == '!' || r == ';' ||
			(r == '.' && (i+1 == len(query) || query[i+1] == ' '))
		if !end {
			continue
		}
		parts = append(parts, query[start:i])
		start = i + 1
	}
	parts = append(parts, query[start:])
	var out []string
	for _, s := range parts {
		if s = strings.TrimSpace(s); len(textutil.Keywords(s)) >= 3 {
			out = append(out, s)
		}
	}
	if len(out) < 2 {
		return nil
	}
	if len(out) > maxFacets {
		out = out[:maxFacets]
	}
	return out
}

// SystemPrompt renders the persona for one query: the identity core, the
// retrieved knowledge, and grounding instructions.
func (p *Persona) SystemPrompt(k *Knowledge) string {
	var b strings.Builder
	b.WriteString("<role>\n" + p.Core + "\n</role>\n\n<knowledge>\n")
	if k.Empty() {
		b.WriteString("(Nothing in your knowledge base matches this request.)\n")
	} else {
		b.WriteString("This is the part of your own working knowledge that is relevant to the current request. Apply it exactly; rules are binding.\n")
		b.WriteString(k.Text())
	}
	b.WriteString("</knowledge>\n\n<instructions>\n")
	b.WriteString("Answer as this persona. Base every policy, number and procedure on the knowledge above. ")
	b.WriteString("Never present a requirement, step or figure as policy unless it appears in the knowledge above; ")
	b.WriteString("if you add general professional advice, label it clearly as general practice. ")
	b.WriteString("If the knowledge above does not cover the question, say so plainly instead of guessing.")
	if p.Spec.Language != "" {
		b.WriteString(" Answer in " + p.Spec.Language + " unless the user writes in another language.")
	}
	b.WriteString("\n</instructions>")
	return b.String()
}

// ChatOptions tunes Chat.
type ChatOptions struct {
	Retrieve RetrieveOptions
	// Context is extra material appended to the system prompt, such as a
	// memory block about the current user (see package memory).
	Context     string
	Temperature *float64
	MaxTokens   int
}

// Reply is a persona's answer with the context it was produced from.
type Reply struct {
	Content   string
	System    string // the system prompt that was used
	Knowledge *Knowledge
	Usage     llm.Usage
}

// Chat answers the last user message in messages as the persona.
// messages is the conversation so far (user/assistant turns, no system
// message); the persona supplies the system prompt.
func (p *Persona) Chat(ctx context.Context, c llm.Client, messages []llm.Message, opt ChatOptions) (*Reply, error) {
	return p.chat(ctx, c, messages, opt, nil)
}

// ChatStream is Chat with the answer delivered as it is generated:
// onDelta receives each piece of text. It streams when c implements
// llm.Streamer; otherwise the whole answer arrives as one piece. The Reply
// holds the complete answer.
func (p *Persona) ChatStream(ctx context.Context, c llm.Client, messages []llm.Message, opt ChatOptions, onDelta func(string) error) (*Reply, error) {
	if onDelta == nil {
		onDelta = func(string) error { return nil }
	}
	return p.chat(ctx, c, messages, opt, onDelta)
}

func (p *Persona) chat(ctx context.Context, c llm.Client, messages []llm.Message, opt ChatOptions, onDelta func(string) error) (*Reply, error) {
	// Retrieve on the last two user turns so follow-ups ("and for travel?")
	// still find the knowledge the conversation is about.
	var userTurns []string
	for i := len(messages) - 1; i >= 0 && len(userTurns) < 2; i-- {
		if messages[i].Role == "user" {
			userTurns = append([]string{messages[i].Content}, userTurns...)
		}
	}
	if len(userTurns) == 0 {
		return nil, errors.New("persona: no user message to answer")
	}
	k, err := p.Retrieve(ctx, strings.Join(userTurns, "\n"), opt.Retrieve)
	if err != nil {
		return nil, err
	}
	system := p.SystemPrompt(k)
	if opt.Context != "" {
		system += "\n\n" + opt.Context
	}
	req := llm.Request{
		Messages:    append([]llm.Message{{Role: "system", Content: system}}, messages...),
		Temperature: opt.Temperature,
		MaxTokens:   opt.MaxTokens,
	}
	var resp llm.Response
	if onDelta == nil {
		resp, err = c.Complete(ctx, req)
	} else {
		resp, err = llm.StreamOrComplete(ctx, c, req, onDelta)
	}
	if err != nil {
		return nil, err
	}
	return &Reply{Content: resp.Content, System: system, Knowledge: k, Usage: resp.Usage}, nil
}
