package persona

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"go.vicoworks.com/open-persona/graph"
	"go.vicoworks.com/open-persona/recall"
)

// RankRule multiplies the retrieval score of the items it matches. A pack
// whose knowledge mixes current and outdated material (a statute and the law
// it replaced, this year's price list and last year's) uses rules to rank
// the current material first without deleting the rest.
//
// Patterns are Go regular expressions. Match and Except are tested against
// an item's title and the opening of its body; IfQuery and UnlessQuery
// against the query. MetaMatch tests the item's metadata (UnitMeta): every
// entry must match, so {"status": "^repealed$"} picks out repealed units
// without guessing from their text. A rule needs Match, MetaMatch or both.
type RankRule struct {
	Name        string  `json:"name,omitempty"`
	Match       string  `json:"match,omitempty"`        // the rule applies to items matching this
	Except      string  `json:"except,omitempty"`       // ...but not to items matching this
	IfQuery     string  `json:"if_query,omitempty"`     // only when the query matches this
	UnlessQuery string  `json:"unless_query,omitempty"` // never when the query matches this
	Factor      float64 `json:"factor"`                 // score multiplier, > 0 (below 1 demotes)
	// MetaMatch maps metadata fields to patterns: "status", "kind",
	// "citation" (any cited provision, by label or key), "doc" (any cited
	// document), "replaced_by" (any replacement), "validity" ("in_force",
	// "not_yet" or "no_longer" at the query's date), or any Extra key.
	MetaMatch map[string]string `json:"meta_match,omitempty"`
}

// defaultPool is how many times the budget retrieval fetches when rules are
// set, so that a rule can promote an item from below the cut.
const defaultPool = 3

// ruleHead is how much of an item's body the item patterns see; citations
// and status notes sit at the start.
const ruleHead = 400

type rankRule struct {
	match, except, ifQuery, unlessQuery *regexp.Regexp
	meta                                map[string]*regexp.Regexp
	factor                              float64
}

func compileRules(rules []RankRule) ([]rankRule, error) {
	out := make([]rankRule, 0, len(rules))
	for i, r := range rules {
		name := r.Name
		if name == "" {
			name = fmt.Sprintf("#%d", i+1)
		}
		if r.Match == "" && len(r.MetaMatch) == 0 {
			return nil, fmt.Errorf("persona: rank rule %s: match and meta_match are empty", name)
		}
		if r.Factor <= 0 {
			return nil, fmt.Errorf("persona: rank rule %s: factor must be > 0", name)
		}
		var c rankRule
		c.factor = r.Factor
		for _, p := range []struct {
			src string
			dst **regexp.Regexp
		}{{r.Match, &c.match}, {r.Except, &c.except}, {r.IfQuery, &c.ifQuery}, {r.UnlessQuery, &c.unlessQuery}} {
			if p.src == "" {
				continue
			}
			re, err := regexp.Compile(p.src)
			if err != nil {
				return nil, fmt.Errorf("persona: rank rule %s: %w", name, err)
			}
			*p.dst = re
		}
		for field, pattern := range r.MetaMatch {
			re, err := regexp.Compile(pattern)
			if err != nil {
				return nil, fmt.Errorf("persona: rank rule %s: meta_match %s: %w", name, field, err)
			}
			if c.meta == nil {
				c.meta = map[string]*regexp.Regexp{}
			}
			c.meta[field] = re
		}
		out = append(out, c)
	}
	return out, nil
}

// matches reports whether the rule applies to an item.
func (r rankRule) matches(head string, n *graph.Node, m UnitMeta, asOf time.Time) bool {
	if r.match != nil && !r.match.MatchString(head) {
		return false
	}
	if r.except != nil && r.except.MatchString(head) {
		return false
	}
	for field, re := range r.meta {
		if !re.MatchString(metaField(field, n, m, asOf)) {
			return false
		}
	}
	return true
}

// metaField renders one metadata field as text for MetaMatch. Lists are
// joined with newlines, so a pattern can match any element.
func metaField(field string, n *graph.Node, m UnitMeta, asOf time.Time) string {
	switch field {
	case "status":
		return m.Status
	case "kind":
		return string(n.Kind)
	case "citation":
		var s []string
		for _, c := range m.Citations {
			s = append(s, c.String(), c.Key())
		}
		return strings.Join(s, "\n")
	case "doc":
		var s []string
		for _, c := range m.Citations {
			s = append(s, c.Doc)
		}
		return strings.Join(s, "\n")
	case "replaced_by":
		return strings.Join(citationLabels(m.ReplacedBy), "\n")
	case "validity":
		switch m.ValidAt(asOf) {
		case NotYet:
			return "not_yet"
		case NoLonger:
			return "no_longer"
		}
		return "in_force"
	}
	return m.Extra[field]
}

// applyRules rescales, reorders and de-duplicates fused items. An item
// repeats an earlier one when its title or its opening text is the same.
func applyRules(rules []rankRule, query string, items []recall.Item, metaOf func(*graph.Node) UnitMeta, asOf time.Time) []recall.Item {
	var active []rankRule
	for _, r := range rules {
		if (r.ifQuery == nil || r.ifQuery.MatchString(query)) && (r.unlessQuery == nil || !r.unlessQuery.MatchString(query)) {
			active = append(active, r)
		}
	}
	out := make([]recall.Item, 0, len(items))
	for _, it := range items {
		head := it.Node.Title + " " + firstRunes(it.Node.Body, ruleHead)
		m := metaOf(it.Node)
		for _, r := range active {
			if r.matches(head, it.Node, m, asOf) {
				it.Score *= r.factor
			}
		}
		out = append(out, it)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	seen := map[string]bool{}
	kept := out[:0]
	for _, it := range out {
		t, b := squashText(it.Node.Title), squashText(firstRunes(it.Node.Body, 160))
		if (t != "" && seen["t:"+t]) || (b != "" && seen["b:"+b]) {
			continue
		}
		if t != "" {
			seen["t:"+t] = true
		}
		if b != "" {
			seen["b:"+b] = true
		}
		kept = append(kept, it)
	}
	return kept
}

func firstRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func squashText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}
