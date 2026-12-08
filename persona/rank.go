package persona

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"go.vicoworks.com/open-persona/recall"
)

// RankRule multiplies the retrieval score of the items it matches. A pack
// whose knowledge mixes current and outdated material (a statute and the law
// it replaced, this year's price list and last year's) uses rules to rank
// the current material first without deleting the rest.
//
// Patterns are Go regular expressions. Match and Except are tested against
// an item's title and the opening of its body; IfQuery and UnlessQuery
// against the query.
type RankRule struct {
	Name        string  `json:"name,omitempty"`
	Match       string  `json:"match"`                  // the rule applies to items matching this
	Except      string  `json:"except,omitempty"`       // ...but not to items matching this
	IfQuery     string  `json:"if_query,omitempty"`     // only when the query matches this
	UnlessQuery string  `json:"unless_query,omitempty"` // never when the query matches this
	Factor      float64 `json:"factor"`                 // score multiplier, > 0 (below 1 demotes)
}

// defaultPool is how many times the budget retrieval fetches when rules are
// set, so that a rule can promote an item from below the cut.
const defaultPool = 3

// ruleHead is how much of an item's body the item patterns see; citations
// and status notes sit at the start.
const ruleHead = 400

type rankRule struct {
	match, except, ifQuery, unlessQuery *regexp.Regexp
	factor                              float64
}

func compileRules(rules []RankRule) ([]rankRule, error) {
	out := make([]rankRule, 0, len(rules))
	for i, r := range rules {
		name := r.Name
		if name == "" {
			name = fmt.Sprintf("#%d", i+1)
		}
		if r.Match == "" {
			return nil, fmt.Errorf("persona: rank rule %s: match is empty", name)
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
		out = append(out, c)
	}
	return out, nil
}

// applyRules rescales, reorders and de-duplicates fused items. An item
// repeats an earlier one when its title or its opening text is the same.
func applyRules(rules []rankRule, query string, items []recall.Item) []recall.Item {
	var active []rankRule
	for _, r := range rules {
		if (r.ifQuery == nil || r.ifQuery.MatchString(query)) && (r.unlessQuery == nil || !r.unlessQuery.MatchString(query)) {
			active = append(active, r)
		}
	}
	out := make([]recall.Item, 0, len(items))
	for _, it := range items {
		head := it.Node.Title + " " + firstRunes(it.Node.Body, ruleHead)
		for _, r := range active {
			if r.match.MatchString(head) && (r.except == nil || !r.except.MatchString(head)) {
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
