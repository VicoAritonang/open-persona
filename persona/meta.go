package persona

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.vicoworks.com/open-persona/graph"
)

// Citation is a canonical reference to a provision: a document, and
// optionally an article and a clause in it ("UU 1/2023", "433", "(2)").
// The library does not interpret the parts; a domain decides what they
// mean through its CitationParser or the spec's citation patterns.
type Citation struct {
	Doc     string `json:"doc"`
	Article string `json:"article,omitempty"`
	Clause  string `json:"clause,omitempty"`
	// Label is how the citation is written for people ("Pasal 433 ayat (2)
	// UU 1/2023"). Optional; String composes one when it is empty.
	Label string `json:"label,omitempty"`
}

// Key is the citation's identity: the slugged parts joined by colons,
// such as "uu-1-2023:433" or "uu-1-2023:433:2". It is "" without a Doc.
func (c Citation) Key() string {
	doc := keyPart(c.Doc)
	if doc == "" {
		return ""
	}
	key := doc
	if a := keyPart(c.Article); a != "" {
		key += ":" + a
		if cl := keyPart(c.Clause); cl != "" {
			key += ":" + cl
		}
	}
	return key
}

// String is the Label, or the parts in reading order ("433 (2) UU 1/2023").
func (c Citation) String() string {
	if c.Label != "" {
		return c.Label
	}
	var parts []string
	for _, p := range []string{c.Article, c.Clause, c.Doc} {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " ")
}

// doc returns the citation of the whole document this one points into.
func (c Citation) doc() Citation { return Citation{Doc: c.Doc} }

func keyPart(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r > 127 {
			b.WriteRune(r)
			dash = false
		} else if b.Len() > 0 && !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// UnitMeta is the structured metadata of a knowledge unit: what it cites,
// its status in its domain, and when it applies. A unit without metadata
// is valid at all times, which is how packs trained before metadata
// existed behave.
type UnitMeta struct {
	Citations []Citation `json:"citations,omitempty"` // the provisions the unit states or applies
	// Status is the domain's own word for the unit's standing ("in force",
	// "repealed", "berlaku", "dicabut"). The library shows it, and rank
	// rules can match it; validity is decided by the dates.
	Status     string     `json:"status,omitempty"`
	ValidFrom  *time.Time `json:"valid_from,omitempty"`  // in force from (inclusive)
	ValidUntil *time.Time `json:"valid_until,omitempty"` // no longer in force from (exclusive)
	Replaces   []Citation `json:"replaces,omitempty"`    // older provisions this one replaces
	ReplacedBy []Citation `json:"replaced_by,omitempty"` // newer provisions that replace this one
	// Removed is set by Trainer.Update with KeepHistory on a unit whose
	// material left the corpus; the unit is kept as history, not in force.
	Removed *time.Time        `json:"removed,omitempty"`
	Extra   map[string]string `json:"extra,omitempty"`
}

// IsZero reports whether m holds nothing.
func (m UnitMeta) IsZero() bool {
	return len(m.Citations) == 0 && m.Status == "" && m.ValidFrom == nil && m.ValidUntil == nil &&
		len(m.Replaces) == 0 && len(m.ReplacedBy) == 0 && m.Removed == nil && len(m.Extra) == 0
}

// Until is the end of validity: ValidUntil or Removed, whichever is first.
func (m UnitMeta) Until() *time.Time {
	switch {
	case m.ValidUntil == nil:
		return m.Removed
	case m.Removed == nil || m.ValidUntil.Before(*m.Removed):
		return m.ValidUntil
	}
	return m.Removed
}

// Validity of a unit at a point in time.
const (
	InForce  = 0
	NotYet   = -1 // ValidFrom is after the time
	NoLonger = 1  // ValidUntil (or Removed) is at or before the time
)

// ValidAt reports whether the unit applies at t: InForce, NotYet or NoLonger.
func (m UnitMeta) ValidAt(t time.Time) int {
	if m.ValidFrom != nil && t.Before(*m.ValidFrom) {
		return NotYet
	}
	if u := m.Until(); u != nil && !t.Before(*u) {
		return NoLonger
	}
	return InForce
}

// HasValidity reports whether the unit carries any dates.
func (m UnitMeta) HasValidity() bool { return m.ValidFrom != nil || m.Until() != nil }

// overlay copies the fields set in o over m. Citations are merged.
func (m *UnitMeta) overlay(o UnitMeta) {
	m.Citations = mergeCitations(m.Citations, o.Citations)
	if o.Status != "" {
		m.Status = o.Status
	}
	if o.ValidFrom != nil {
		m.ValidFrom = o.ValidFrom
	}
	if o.ValidUntil != nil {
		m.ValidUntil = o.ValidUntil
	}
	m.Replaces = mergeCitations(m.Replaces, o.Replaces)
	m.ReplacedBy = mergeCitations(m.ReplacedBy, o.ReplacedBy)
	if o.Removed != nil {
		m.Removed = o.Removed
	}
	for k, v := range o.Extra {
		if m.Extra == nil {
			m.Extra = map[string]string{}
		}
		m.Extra[k] = v
	}
}

func (m UnitMeta) clone() UnitMeta {
	c := m
	c.Citations = append([]Citation(nil), m.Citations...)
	c.Replaces = append([]Citation(nil), m.Replaces...)
	c.ReplacedBy = append([]Citation(nil), m.ReplacedBy...)
	if m.Extra != nil {
		c.Extra = make(map[string]string, len(m.Extra))
		for k, v := range m.Extra {
			c.Extra[k] = v
		}
	}
	return c
}

// mergeCitations appends the citations of b that a lacks (by Key, or by
// String for citations without a key).
func mergeCitations(a, b []Citation) []Citation {
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]bool, len(a))
	id := func(c Citation) string {
		if k := c.Key(); k != "" {
			return k
		}
		return "~" + c.String()
	}
	for _, c := range a {
		seen[id(c)] = true
	}
	for _, c := range b {
		if c.Doc == "" && c.Label == "" {
			continue
		}
		if k := id(c); !seen[k] {
			seen[k] = true
			a = append(a, c)
		}
	}
	return a
}

func citationLabels(cs []Citation) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.String())
	}
	return out
}

// unitMeta decodes the metadata of a unit node. Source nodes keep theirs
// inside their chunk record.
func unitMeta(n *graph.Node) UnitMeta {
	var m UnitMeta
	if n == nil || n.Meta == "" {
		return m
	}
	if n.Kind == KindSource {
		var rec chunkRecord
		if json.Unmarshal([]byte(n.Meta), &rec) == nil && rec.Meta != nil {
			return *rec.Meta
		}
		return m
	}
	json.Unmarshal([]byte(n.Meta), &m)
	return m
}

// CitationParser finds canonical citations in text. A domain implements
// it (or declares Spec.Citations patterns) so that references written in
// many ways ("Pasal 378 KUHP", "pasal 378 Kitab Undang-Undang Hukum
// Pidana") become one node in the graph.
type CitationParser interface {
	Parse(text string) []Citation
}

// CitationPattern is a citation parser written as data, stored in the
// spec so the pack carries it to runtime. Pattern is a Go regular
// expression with the named groups doc, article and clause (each
// optional). Doc, when set, is the document for matches that have no doc
// group (a pattern for one code: `(?i)pasal\s+(?P<article>\d+)\s+KUHP`).
// Aliases map a matched doc, compared without case and punctuation, to its
// canonical name ("kitab undang-undang hukum pidana" -> "KUHP"). Label is
// how a match is written, with {doc}, {article} and {clause} filled in
// ("Pasal {article} {doc}").
type CitationPattern struct {
	Pattern string            `json:"pattern"`
	Doc     string            `json:"doc,omitempty"`
	Aliases map[string]string `json:"aliases,omitempty"`
	Label   string            `json:"label,omitempty"`
}

type patternParser []compiledPattern

type compiledPattern struct {
	re      *regexp.Regexp
	doc     string
	aliases map[string]string
	label   string
}

// NewPatternParser compiles citation patterns into a CitationParser.
func NewPatternParser(patterns []CitationPattern) (CitationParser, error) {
	out := make(patternParser, 0, len(patterns))
	for i, p := range patterns {
		re, err := regexp.Compile(p.Pattern)
		if err != nil {
			return nil, fmt.Errorf("persona: citation pattern #%d: %w", i+1, err)
		}
		names := re.SubexpNames()
		hasDoc := false
		for _, n := range names {
			hasDoc = hasDoc || n == "doc"
		}
		if !hasDoc && p.Doc == "" {
			return nil, fmt.Errorf("persona: citation pattern #%d: needs a (?P<doc>...) group or a doc", i+1)
		}
		aliases := make(map[string]string, len(p.Aliases))
		for k, v := range p.Aliases {
			aliases[keyPart(k)] = v
		}
		out = append(out, compiledPattern{re: re, doc: p.Doc, aliases: aliases, label: p.Label})
	}
	return out, nil
}

// Parse implements CitationParser. Citations come out in order of first
// appearance, without repeats.
func (pp patternParser) Parse(text string) []Citation {
	type found struct {
		pos int
		c   Citation
	}
	var all []found
	for _, p := range pp {
		names := p.re.SubexpNames()
		for _, m := range p.re.FindAllStringSubmatchIndex(text, -1) {
			c := Citation{Doc: p.doc}
			for gi, name := range names {
				if name == "" || m[2*gi] < 0 {
					continue
				}
				v := strings.TrimSpace(text[m[2*gi]:m[2*gi+1]])
				switch name {
				case "doc":
					c.Doc = v
				case "article":
					c.Article = v
				case "clause":
					c.Clause = v
				}
			}
			if canon, ok := p.aliases[keyPart(c.Doc)]; ok {
				c.Doc = canon
			}
			if p.label != "" {
				c.Label = strings.TrimSpace(strings.NewReplacer("{doc}", c.Doc, "{article}", c.Article, "{clause}", c.Clause).Replace(p.label))
				c.Label = strings.Join(strings.Fields(c.Label), " ")
			}
			if c.Key() != "" {
				all = append(all, found{m[0], c})
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].pos < all[j].pos })
	var out []Citation
	for _, f := range all {
		out = mergeCitations(out, []Citation{f.c})
	}
	return out
}

// CitationRelation links two provisions, such as an old article and the
// article that replaced it. Trainer.Relations takes a table of them (the
// equivalence table between an old code and a new one); Rel defaults to
// RelReplacedBy.
type CitationRelation struct {
	From Citation `json:"from"`
	To   Citation `json:"to"`
	Rel  string   `json:"rel,omitempty"`
}

// Relations between citation nodes.
const (
	RelReplacedBy = "replaced_by" // old provision -> the provision that replaced it
	RelAmendedBy  = "amended_by"  // provision -> the provision that amended it
)

// Source metadata keys with a meaning to the library (see ParseSource).
// Any other key is kept in UnitMeta.Extra.
var sourceMetaKeys = map[string]bool{
	"status": true, "valid_from": true, "valid_until": true, "replaced_by": true, "replaces": true,
	"citation": true, "citations": true, "doc": true,
}

// ParseSource splits a YAML-style front matter block off text:
//
//	---
//	doc: UU 8/1981
//	status: dicabut
//	valid_until: 2026-01-02
//	replaced_by: UU 20/2025
//	---
//	# Kitab Undang-Undang Hukum Acara Pidana
//
// The block holds "key: value" lines (values may be quoted; lists are
// written "a; b" or "[a, b]"). It becomes Source.Meta, which every unit
// extracted from the source inherits: status, valid_from and valid_until
// (dates as 2006-01-02 or RFC 3339), replaced_by and replaces (citations),
// doc or citation (what the whole source is). Text without a block is
// returned whole with nil Meta.
func ParseSource(name, text string) Source {
	src := Source{Name: name, Text: text}
	t := strings.TrimPrefix(strings.ReplaceAll(text, "\r\n", "\n"), "\ufeff")
	if !strings.HasPrefix(t, "---\n") {
		return src
	}
	end := strings.Index(t[4:], "\n---")
	if end < 0 {
		return src
	}
	block, rest := t[4:4+end], t[4+end+4:]
	if i := strings.IndexByte(rest, '\n'); i >= 0 && strings.TrimSpace(rest[:i]) == "" {
		rest = rest[i+1:]
	} else if strings.TrimSpace(rest) == "" {
		rest = ""
	}
	meta := map[string]string{}
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		meta[strings.ToLower(strings.TrimSpace(k))] = v
	}
	src.Text, src.Meta = rest, meta
	return src
}

// listValues splits "a; b" or "[a, b]" into its items.
func listValues(v string) []string {
	v = strings.TrimSpace(v)
	sep := ";"
	if strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]") {
		v, sep = v[1:len(v)-1], ","
	}
	var out []string
	for _, x := range strings.Split(v, sep) {
		if x = strings.Trim(strings.TrimSpace(x), `"'`); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// parseDate accepts 2006-01-02 or RFC 3339.
func parseDate(v string) (*time.Time, error) {
	v = strings.TrimSpace(v)
	for _, layout := range []string{"2006-01-02", time.RFC3339} {
		if t, err := time.Parse(layout, v); err == nil {
			t = t.UTC()
			return &t, nil
		}
	}
	return nil, fmt.Errorf("bad date %q (use 2006-01-02)", v)
}

// sourceUnitMeta turns a source's metadata into the metadata its units
// inherit. Citations in values are parsed with parser when one is set
// and finds any; otherwise a value is taken as a document name.
func sourceUnitMeta(meta map[string]string, parser CitationParser) (UnitMeta, error) {
	var m UnitMeta
	cites := func(v string) []Citation {
		var out []Citation
		for _, x := range listValues(v) {
			var found []Citation
			if parser != nil {
				found = parser.Parse(x)
			}
			if len(found) == 0 {
				found = []Citation{{Doc: x}}
			}
			out = mergeCitations(out, found)
		}
		return out
	}
	var err error
	for k, v := range meta {
		switch k {
		case "status":
			m.Status = v
		case "valid_from":
			if m.ValidFrom, err = parseDate(v); err != nil {
				return m, fmt.Errorf("valid_from: %w", err)
			}
		case "valid_until":
			if m.ValidUntil, err = parseDate(v); err != nil {
				return m, fmt.Errorf("valid_until: %w", err)
			}
		case "replaced_by":
			m.ReplacedBy = cites(v)
		case "replaces":
			m.Replaces = cites(v)
		case "doc", "citation", "citations":
			m.Citations = mergeCitations(m.Citations, cites(v))
		default:
			if m.Extra == nil {
				m.Extra = map[string]string{}
			}
			m.Extra[k] = v
		}
	}
	return m, nil
}

// UnmarshalJSON accepts dates as 2006-01-02 as well as RFC 3339, since
// models and hand-written metadata often write plain dates.
func (m *UnitMeta) UnmarshalJSON(data []byte) error {
	type plain UnitMeta
	var aux struct {
		plain
		ValidFrom  string `json:"valid_from"`
		ValidUntil string `json:"valid_until"`
		Removed    string `json:"removed"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*m = UnitMeta(aux.plain)
	for _, d := range []struct {
		name string
		src  string
		dst  **time.Time
	}{{"valid_from", aux.ValidFrom, &m.ValidFrom}, {"valid_until", aux.ValidUntil, &m.ValidUntil}, {"removed", aux.Removed, &m.Removed}} {
		if d.src == "" {
			continue
		}
		t, err := parseDate(d.src)
		if err != nil {
			return fmt.Errorf("%s: %w", d.name, err)
		}
		*d.dst = t
	}
	return nil
}
