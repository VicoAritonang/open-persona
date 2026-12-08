package persona

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"go.vicoworks.com/open-persona/graph"
	"go.vicoworks.com/open-persona/internal/textutil"
)

// previousPack is what Update reuses from the pack it updates.
type previousPack struct {
	p    *Persona
	spec Spec

	// Extractions by chunk ID (packs with chunk records) or, for packs
	// written before chunk records existed, by chunk title and text.
	byID   map[string][]rawUnit
	legacy map[string][]rawUnit
	// Chunk identities (ID or title+text) per source document.
	sources map[string]map[string]bool
	chunks  int

	units      map[string]*unit // every unit by key (normalized title)
	vectors    map[string]int64 // embedding hash of a node's text -> node ID
	embedModel string

	changelog       []ChangelogEntry
	eval            *EvalResult
	core, coreInput string
}

func legacyKey(title, text string) string { return title + "\x00" + text }

// sourceOfTitle is the document part of a chunk title ("doc > A" -> "doc").
func sourceOfTitle(title string) string {
	name, _, _ := strings.Cut(title, " > ")
	return name
}

func loadPrevious(ctx context.Context, path string) (*previousPack, error) {
	p, err := Open(path)
	if err != nil {
		return nil, err
	}
	pp := &previousPack{p: p, spec: p.Spec, core: p.Core, byID: map[string][]rawUnit{}, legacy: map[string][]rawUnit{},
		sources: map[string]map[string]bool{}, units: map[string]*unit{}, vectors: map[string]int64{}, embedModel: p.EmbedModel}
	fail := func(err error) (*previousPack, error) {
		p.Close()
		return nil, err
	}
	get := func(k string) string { v, _ := p.store.GetMeta(ctx, k); return v }
	pp.coreInput = get("core_input")
	if v := get("changelog"); v != "" {
		json.Unmarshal([]byte(v), &pp.changelog)
	}
	if v := get("eval"); v != "" {
		pp.eval = new(EvalResult)
		if json.Unmarshal([]byte(v), pp.eval) != nil {
			pp.eval = nil
		}
	}
	embedVersion := get("embed_text")

	srcNodes, err := p.store.List(ctx, scope, KindSource, 1<<30)
	if err != nil {
		return fail(err)
	}
	legacyNode := map[int64]string{} // chunk node -> legacy key
	sameAs := map[string]string{}
	srcMeta := map[int64]UnitMeta{}
	for _, n := range srcNodes {
		var rec chunkRecord
		identity, source := "", ""
		if n.Meta != "" && json.Unmarshal([]byte(n.Meta), &rec) == nil && rec.ID != "" {
			identity, source = rec.ID, rec.Source
			if rec.SameAs != "" {
				sameAs[rec.ID] = rec.SameAs
			} else {
				pp.byID[rec.ID] = rec.Units
			}
			if rec.Meta != nil {
				srcMeta[n.ID] = *rec.Meta
			}
		} else {
			identity, source = legacyKey(n.Title, n.Body), sourceOfTitle(n.Title)
			legacyNode[n.ID] = identity
			pp.legacy[identity] = []rawUnit{}
		}
		if pp.sources[source] == nil {
			pp.sources[source] = map[string]bool{}
		}
		pp.sources[source][identity] = true
		pp.chunks++
	}
	for id, target := range sameAs {
		if units, ok := pp.byID[target]; ok {
			pp.byID[id] = units
		}
	}

	all, err := p.Units(ctx)
	if err != nil {
		return fail(err)
	}
	nodeOf := map[int64]*graph.Node{}
	for _, u := range all {
		cu := &unit{rawUnit: rawUnit{Kind: u.Kind, Title: u.Title, Body: u.Body, Tags: u.Tags}, meta: u.Meta}
		pp.units[textutil.Normalize(u.Title)] = cu
		nodeOf[u.ID] = &graph.Node{ID: u.ID, Kind: graph.Kind(u.Kind), Title: u.Title, Body: u.Body}
		if pp.embedModel != "" {
			text := embedTextV1(nodeOf[u.ID])
			if embedVersion != "" {
				text = embedText(nodeOf[u.ID], u.Tags, u.Meta)
			}
			pp.vectors[hashOf("embed", pp.embedModel, text)] = u.ID
		}
	}
	if pp.embedModel != "" {
		for _, n := range srcNodes {
			text := embedTextV1(n)
			if embedVersion != "" {
				text = embedText(n, nil, srcMeta[n.ID])
			}
			pp.vectors[hashOf("embed", pp.embedModel, text)] = n.ID
		}
	}
	// Reconstruct the extraction of chunks written before chunk records:
	// the units derived from each chunk, as the model would have returned
	// them.
	if len(legacyNode) > 0 {
		ids := make([]int64, 0, len(all))
		byID := map[int64]Unit{}
		for _, u := range all {
			ids = append(ids, u.ID)
			byID[u.ID] = u
		}
		for start := 0; start < len(ids); start += 500 {
			links, err := p.store.Outgoing(ctx, ids[start:min(start+500, len(ids))], graph.RelSource, 1<<20)
			if err != nil {
				return fail(err)
			}
			for _, l := range links {
				key, ok := legacyNode[l.Node.ID]
				if !ok {
					continue
				}
				u := byID[l.From]
				raw := rawUnit{Kind: u.Kind, Title: u.Title, Body: u.Body, Tags: u.Tags}
				if !u.Meta.IsZero() {
					m := u.Meta
					raw.Meta = &m
				}
				pp.legacy[key] = append(pp.legacy[key], raw)
			}
		}
	}
	return pp, nil
}

// close releases the previous pack; it is safe to call twice and on nil.
func (pp *previousPack) close() {
	if pp != nil && pp.p != nil {
		pp.p.Close()
		pp.p = nil
	}
}

// extraction returns the previous pack's extraction of a chunk with the
// same content.
func (pp *previousPack) extraction(c chunk) ([]rawUnit, bool) {
	if pp == nil {
		return nil, false
	}
	if units, ok := pp.byID[c.id]; ok {
		return units, true
	}
	units, ok := pp.legacy[legacyKey(c.title, c.text)]
	return units, ok
}

func (pp *previousPack) has(c chunk) (string, bool) {
	if _, ok := pp.byID[c.id]; ok {
		return c.id, true
	}
	key := legacyKey(c.title, c.text)
	_, ok := pp.legacy[key]
	return key, ok
}

// retire returns the previous units that the new build no longer has,
// marked removed at now (units retired earlier keep their date).
func (pp *previousPack) retire(units []*unit, now time.Time) []*unit {
	current := make(map[string]bool, len(units))
	for _, u := range units {
		current[textutil.Normalize(u.Title)] = true
	}
	var out []*unit
	for key, u := range pp.units {
		if current[key] {
			continue
		}
		r := &unit{rawUnit: u.rawUnit, meta: u.meta.clone()}
		if r.meta.Removed == nil {
			at := now
			r.meta.Removed = &at
		}
		out = append(out, r)
	}
	sortUnits(out)
	return out
}

func sortUnits(us []*unit) {
	sort.Slice(us, func(i, j int) bool { return us[i].Title < us[j].Title })
}

// changes compares the new build with the previous pack.
func (pp *previousPack) changes(chunks []chunk, sources []Source, units []*unit) *Changes {
	ch := &Changes{From: pp.spec.Version}
	matched := map[string]map[string]bool{} // source -> previous identities still present
	added := map[string]int{}
	for _, c := range chunks {
		name := sources[c.src].Name
		if id, ok := pp.has(c); ok {
			ch.ChunksKept++
			if matched[name] == nil {
				matched[name] = map[string]bool{}
			}
			matched[name][id] = true
		} else {
			ch.ChunksAdded++
			added[name]++
		}
	}
	ch.ChunksRemoved = pp.chunks - ch.ChunksKept
	if ch.ChunksRemoved < 0 {
		ch.ChunksRemoved = 0
	}
	present := map[string]bool{}
	for _, src := range sources {
		present[src.Name] = true
		prevSet, existed := pp.sources[src.Name]
		switch {
		case !existed:
			ch.SourcesAdded = append(ch.SourcesAdded, src.Name)
		case added[src.Name] > 0 || len(matched[src.Name]) < len(prevSet):
			ch.SourcesChanged = append(ch.SourcesChanged, src.Name)
		}
	}
	for name := range pp.sources {
		if !present[name] {
			ch.SourcesRemoved = append(ch.SourcesRemoved, name)
		}
	}
	ch.SourcesRemoved = sortedKeys(setOf(ch.SourcesRemoved))
	current := map[string]bool{}
	for _, u := range units {
		key := textutil.Normalize(u.Title)
		current[key] = true
		old, ok := pp.units[key]
		switch {
		case !ok || old.meta.Removed != nil:
			ch.UnitsAdded++
		case old.Body != u.Body || !sameMeta(old.meta, u.meta):
			ch.UnitsChanged++
		}
	}
	for key, u := range pp.units {
		if !current[key] && u.meta.Removed == nil {
			ch.UnitsRemoved++
		}
	}
	return ch
}

func setOf(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

func sameMeta(a, b UnitMeta) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}
