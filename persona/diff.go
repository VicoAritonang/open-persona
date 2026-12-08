package persona

import (
	"context"
	"encoding/json"
	"sort"

	"go.vicoworks.com/open-persona/internal/textutil"
)

// PackDiff is what changed between two packs: an audit of a knowledge
// update.
type PackDiff struct {
	From, To string // the two versions
	// Sources added, removed, or whose passages changed.
	SourcesAdded   []string `json:"sources_added,omitempty"`
	SourcesRemoved []string `json:"sources_removed,omitempty"`
	SourcesChanged []string `json:"sources_changed,omitempty"`
	// Units by title: added, removed, with a new body, or with new
	// metadata only (a changed status or date).
	UnitsAdded   []string     `json:"units_added,omitempty"`
	UnitsRemoved []string     `json:"units_removed,omitempty"`
	UnitsChanged []string     `json:"units_changed,omitempty"`
	MetaChanged  []MetaChange `json:"meta_changed,omitempty"`
}

// MetaChange is a unit whose metadata changed.
type MetaChange struct {
	Title string   `json:"title"`
	From  UnitMeta `json:"from"`
	To    UnitMeta `json:"to"`
}

// Empty reports whether the packs hold the same knowledge.
func (d *PackDiff) Empty() bool {
	return len(d.SourcesAdded)+len(d.SourcesRemoved)+len(d.SourcesChanged)+
		len(d.UnitsAdded)+len(d.UnitsRemoved)+len(d.UnitsChanged)+len(d.MetaChanged) == 0
}

// Diff compares the knowledge of two packs, a (older) and b (newer).
func Diff(ctx context.Context, a, b *Persona) (*PackDiff, error) {
	d := &PackDiff{From: a.Spec.Version, To: b.Spec.Version}
	sa, err := a.sourceChunks(ctx)
	if err != nil {
		return nil, err
	}
	sb, err := b.sourceChunks(ctx)
	if err != nil {
		return nil, err
	}
	for name, chunks := range sb {
		old, ok := sa[name]
		switch {
		case !ok:
			d.SourcesAdded = append(d.SourcesAdded, name)
		case !sameSet(old, chunks):
			d.SourcesChanged = append(d.SourcesChanged, name)
		}
	}
	for name := range sa {
		if _, ok := sb[name]; !ok {
			d.SourcesRemoved = append(d.SourcesRemoved, name)
		}
	}
	ua, err := a.Units(ctx)
	if err != nil {
		return nil, err
	}
	ub, err := b.Units(ctx)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]Unit, len(ua))
	for _, u := range ua {
		byKey[textutil.Normalize(u.Title)] = u
	}
	seen := map[string]bool{}
	for _, u := range ub {
		key := textutil.Normalize(u.Title)
		seen[key] = true
		old, ok := byKey[key]
		switch {
		case !ok:
			d.UnitsAdded = append(d.UnitsAdded, u.Title)
		case old.Body != u.Body:
			d.UnitsChanged = append(d.UnitsChanged, u.Title)
		case !sameMeta(old.Meta, u.Meta):
			d.MetaChanged = append(d.MetaChanged, MetaChange{Title: u.Title, From: old.Meta, To: u.Meta})
		}
	}
	for key, u := range byKey {
		if !seen[key] {
			d.UnitsRemoved = append(d.UnitsRemoved, u.Title)
		}
	}
	for _, list := range [][]string{d.SourcesAdded, d.SourcesRemoved, d.SourcesChanged, d.UnitsAdded, d.UnitsRemoved, d.UnitsChanged} {
		sort.Strings(list)
	}
	sort.Slice(d.MetaChanged, func(i, j int) bool { return d.MetaChanged[i].Title < d.MetaChanged[j].Title })
	return d, nil
}

// sourceChunks maps each source document to the identities of its chunks.
func (p *Persona) sourceChunks(ctx context.Context) (map[string]map[string]bool, error) {
	nodes, err := p.store.List(ctx, scope, KindSource, 1<<30)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]bool{}
	for _, n := range nodes {
		var rec chunkRecord
		name, id := sourceOfTitle(n.Title), hashOf(n.Title, n.Body)
		if n.Meta != "" && json.Unmarshal([]byte(n.Meta), &rec) == nil && rec.ID != "" {
			name = rec.Source
		}
		if out[name] == nil {
			out[name] = map[string]bool{}
		}
		out[name][id] = true
	}
	return out, nil
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}
