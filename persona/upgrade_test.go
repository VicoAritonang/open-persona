package persona

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vicoworks.com/open-persona/graph"
	"go.vicoworks.com/open-persona/llm"
	"go.vicoworks.com/open-persona/recall"
)

const coreReply = `{"identity":"You are Lexa, a legal assistant.","principles":["Cite the law in force."],"style":"Be exact."}`

func isCore(req llm.Request) bool {
	return strings.HasPrefix(req.Messages[0].Content, "You are writing the core identity")
}

// sourceText is the chunk text of an extraction request.
func sourceText(req llm.Request) string {
	_, text, _ := strings.Cut(req.Messages[1].Content, "SOURCE TEXT:\n")
	return text
}

// countingLLM answers core requests with coreReply and extraction requests
// with extract(chunk text), counting the extraction calls.
type countingLLM struct {
	extract func(text string) string
	calls   atomic.Int64
	mu      sync.Mutex
	texts   []string
}

func (c *countingLLM) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	if isCore(req) {
		return llm.Response{Content: coreReply}, nil
	}
	c.calls.Add(1)
	text := sourceText(req)
	c.mu.Lock()
	c.texts = append(c.texts, text)
	c.mu.Unlock()
	return llm.Response{Content: c.extract(text)}, nil
}

// unitsJSON writes an extraction reply.
func unitsJSON(units ...map[string]any) string {
	b, _ := json.Marshal(map[string]any{"units": units})
	return string(b)
}

func u(kind, title, body string, tags []string, meta map[string]any) map[string]any {
	m := map[string]any{"kind": kind, "title": title, "body": body, "tags": tags}
	if meta != nil {
		m["meta"] = meta
	}
	return m
}

func date(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func rankOf(items []recall.Item, titlePart string) int {
	for i, it := range items {
		if strings.Contains(it.Node.Title, titlePart) {
			return i
		}
	}
	return -1
}

func mustOpen(t *testing.T, path string) *Persona {
	t.Helper()
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

// fakeEmbedder maps a text to a deterministic vector and counts texts.
type fakeEmbedder struct {
	texts    atomic.Int64
	maxBatch int // fail requests larger than this (0: no limit)
	fail     error
}

func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if f.fail != nil {
		return nil, f.fail
	}
	if f.maxBatch > 0 && len(texts) > f.maxBatch {
		return nil, fmt.Errorf("request too large: %d texts", len(texts))
	}
	f.texts.Add(int64(len(texts)))
	out := make([][]float32, len(texts))
	for i, t := range texts {
		h := sha256.Sum256([]byte(strings.ToLower(t)))
		v := make([]float32, 8)
		for j := range v {
			v[j] = float32(h[j]) - 128
		}
		out[i] = v
	}
	return out, nil
}

// --- 1. Unit metadata and validity ---------------------------------------

func trainTheftPack(t *testing.T, spec Spec) string {
	t.Helper()
	model := &countingLLM{extract: func(text string) string {
		return unitsJSON(
			u("rule", "Theft penalty (old code)", "WHEN theft THEN the theft penalty is five years.", []string{"theft"},
				map[string]any{"status": "repealed", "valid_until": "2026-01-01"}),
			u("rule", "Stealing sanction (new code)", "WHEN stealing THEN five years or a category V fine; this replaced the theft article.", []string{"fine"},
				map[string]any{"status": "in force", "valid_from": "2026-01-01"}),
		)
	}}
	if spec.Name == "" {
		spec.Name, spec.Role = "Lexa", "Lawyer"
	}
	if spec.Retrieve == nil {
		spec.Retrieve = &RetrieveDefaults{Units: 2, Sources: -1}
	}
	out := filepath.Join(t.TempDir(), "lexa.persona")
	if _, err := (&Trainer{LLM: model}).Train(context.Background(), spec, []Source{{Name: "code", Text: "# Code\n\n## Theft\n\nTheft is punished.\n"}}, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestValidityAsOf(t *testing.T) {
	p := mustOpen(t, trainTheftPack(t, Spec{}))
	ctx := context.Background()
	q := "theft penalty"

	k, err := p.Retrieve(ctx, q, RetrieveOptions{AsOf: date("2026-06-01")})
	if err != nil {
		t.Fatal(err)
	}
	if rankOf(k.Units, "new code") != 0 {
		t.Errorf("2026: the law in force should come first: %s", titles(k.Units))
	}
	if k, _ = p.Retrieve(ctx, q, RetrieveOptions{AsOf: date("2026-06-01"), Validity: ValidityFilter}); rankOf(k.Units, "old code") >= 0 {
		t.Errorf("filter should drop the repealed unit: %s", titles(k.Units))
	}
	if k, _ = p.Retrieve(ctx, q, RetrieveOptions{AsOf: date("2025-06-01")}); rankOf(k.Units, "old code") != 0 {
		t.Errorf("2025: the old code was in force: %s", titles(k.Units))
	}
	if k, _ = p.Retrieve(ctx, q, RetrieveOptions{AsOf: date("2026-06-01"), Validity: ValidityOff}); rankOf(k.Units, "old code") != 0 {
		t.Errorf("validity off should give the plain ranking: %s", titles(k.Units))
	}

	// Metadata is stored on the nodes, the store's own columns included.
	units, err := p.Units(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range units {
		if strings.Contains(x.Title, "old code") && (x.Meta.Status != "repealed" || x.Meta.ValidUntil == nil || !x.Meta.ValidUntil.Equal(date("2026-01-01"))) {
			t.Errorf("old unit meta: %+v", x.Meta)
		}
	}
	nodes, _ := p.store.List(ctx, scope, KindRule, 10)
	for _, n := range nodes {
		if strings.Contains(n.Title, "old code") && !n.InvalidAt.Equal(date("2026-01-01")) {
			t.Errorf("InvalidAt = %v", n.InvalidAt)
		}
	}
}

func TestRankRuleMetaMatch(t *testing.T) {
	spec := Spec{Retrieve: &RetrieveDefaults{Units: 2, Sources: -1, Validity: ValidityOff,
		Rules: []RankRule{{Name: "repealed", MetaMatch: map[string]string{"status": "^repealed$"}, Factor: 0.1}}}}
	p := mustOpen(t, trainTheftPack(t, spec))
	k, err := p.Retrieve(context.Background(), "theft penalty", RetrieveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rankOf(k.Units, "new code") != 0 {
		t.Errorf("meta_match rule ignored: %s", titles(k.Units))
	}
}

// --- 2. Source metadata (front matter) -------------------------------------

const kuhap = `---
doc: UU 8/1981
status: dicabut
valid_until: 2026-01-02
replaced_by: UU 20/2025
note: diganti KUHAP baru
---
# KUHAP

## Penahanan

Penahanan paling lama dua puluh hari dan dapat diperpanjang empat puluh hari.
`

func TestParseSource(t *testing.T) {
	src := ParseSource("kuhap", kuhap)
	if src.Meta["status"] != "dicabut" || src.Meta["valid_until"] != "2026-01-02" || !strings.HasPrefix(src.Text, "# KUHAP") {
		t.Fatalf("parse: %+v", src)
	}
	if s := ParseSource("x", "# No front matter\n\ntext"); s.Meta != nil || s.Text != "# No front matter\n\ntext" {
		t.Errorf("plain text changed: %+v", s)
	}
}

func TestSourceMetaInheritedWithoutReextraction(t *testing.T) {
	model := &countingLLM{extract: func(text string) string {
		return unitsJSON(u("rule", "Batas penahanan", "WHEN penahanan THEN paling lama dua puluh hari.", []string{"penahanan"}, nil))
	}}
	cache := &MemoryCache{}
	tr := &Trainer{LLM: model, Cache: cache}
	spec := Spec{Name: "Lexa", Role: "Lawyer"}
	dir := t.TempDir()
	ctx := context.Background()
	out := filepath.Join(dir, "a.persona")
	report, err := tr.Train(ctx, spec, []Source{ParseSource("kuhap", kuhap)}, out)
	if err != nil {
		t.Fatal(err)
	}
	if report.ByStatus["dicabut"] != 1 {
		t.Errorf("by status: %v", report.ByStatus)
	}
	p := mustOpen(t, out)
	units, _ := p.Units(ctx)
	if len(units) != 1 {
		t.Fatalf("units: %+v", units)
	}
	m := units[0].Meta
	if m.Status != "dicabut" || m.ValidUntil == nil || !m.ValidUntil.Equal(date("2026-01-02")) ||
		len(m.ReplacedBy) != 1 || m.ReplacedBy[0].Doc != "UU 20/2025" || m.Extra["note"] != "diganti KUHAP baru" ||
		len(m.Citations) != 1 || m.Citations[0].Key() != "uu-8-1981" {
		t.Errorf("inherited meta: %+v", m)
	}
	nodes, _ := p.store.List(ctx, scope, KindRule, 1)
	if !nodes[0].InvalidAt.Equal(date("2026-01-02")) {
		t.Errorf("InvalidAt: %v", nodes[0].InvalidAt)
	}

	// Changing only the front matter does not extract again.
	calls := model.calls.Load()
	changed := strings.Replace(kuhap, "status: dicabut", "status: berlaku", 1)
	changed = strings.Replace(changed, "valid_until: 2026-01-02\n", "", 1)
	report, err = tr.Train(ctx, spec, []Source{ParseSource("kuhap", changed)}, filepath.Join(dir, "b.persona"))
	if err != nil {
		t.Fatal(err)
	}
	if model.calls.Load() != calls || report.Extracted != 0 || report.Reused != 1 || report.ByStatus["berlaku"] != 1 {
		t.Errorf("front matter change re-extracted: calls %d -> %d, report %+v", calls, model.calls.Load(), report)
	}
}

// --- 3. Incremental training and stable chunk IDs ---------------------------

func manySources(n int, edit int) []Source {
	srcs := make([]Source, n)
	for i := range srcs {
		para := fmt.Sprintf("Rule %d: the fee for service %d is %d rupiah, payable within %d days.", i, i, 1000*(i+1), 7+i%5)
		if i == edit {
			para = fmt.Sprintf("Rule %d: the fee for service %d is %d rupiah, payable within 30 days.", i, i, 2000*(i+1))
		}
		srcs[i] = Source{Name: fmt.Sprintf("doc%03d", i), Text: fmt.Sprintf("# Service %d\n\n%s\n\n## Contact\n\nOffice %d handles service %d.\n", i, para, i, i)}
	}
	return srcs
}

var ruleNum = regexp.MustCompile(`(Rule|Office) (\d+)`)

func perChunkUnit(text string) string {
	m := ruleNum.FindStringSubmatch(text)
	if m == nil {
		return `{"units":[]}`
	}
	return unitsJSON(u("rule", m[1]+" "+m[2], text, []string{"service " + m[2]}, nil))
}

func chunkKeys(t *testing.T, path string) map[string]string {
	t.Helper()
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	nodes, err := p.store.List(context.Background(), scope, KindSource, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, n := range nodes {
		out[n.Key] = n.Title
	}
	return out
}

func TestUpdateReusesUnchangedChunks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	model := &countingLLM{extract: perChunkUnit}
	emb := &fakeEmbedder{}
	tr := &Trainer{LLM: model, Embedder: emb, EmbedModel: "fake:emb", Concurrency: 8, KeepHistory: true}
	spec := Spec{Name: "Clerk", Role: "Service clerk"}
	v1 := filepath.Join(dir, "v1.persona")
	if _, err := tr.Train(ctx, spec, manySources(200, -1), v1); err != nil {
		t.Fatal(err)
	}
	if model.calls.Load() != 400 {
		t.Fatalf("first train: %d extraction calls", model.calls.Load())
	}
	calls, embedded := model.calls.Load(), emb.texts.Load()

	// Edit one paragraph of one of 200 sources, drop another source.
	sources := manySources(200, 42)
	sources = append(sources[:7], sources[8:]...)
	v2 := filepath.Join(dir, "v2.persona")
	report, err := tr.Update(ctx, v1, Spec{Name: "Clerk", Role: "Service clerk"}, sources, v2)
	if err != nil {
		t.Fatal(err)
	}
	if n := model.calls.Load() - calls; n < 1 || n > 2 {
		t.Errorf("extracted %d chunks, want 1-2", n)
	}
	if report.Extracted != 1 || report.Reused != 397 {
		t.Errorf("report: extracted %d, reused %d", report.Extracted, report.Reused)
	}
	// The edited chunk and its (changed) unit are embedded; nothing else.
	if n := emb.texts.Load() - embedded; n != 2 {
		t.Errorf("embedded %d texts, want 2 (one chunk, one unit)", n)
	}
	ch := report.Changes
	if ch == nil || ch.From != "0.1.0" || ch.ChunksAdded != 1 || ch.ChunksRemoved != 3 || ch.ChunksKept != 397 ||
		strings.Join(ch.SourcesChanged, ",") != "doc042" || strings.Join(ch.SourcesRemoved, ",") != "doc007" ||
		ch.UnitsChanged != 1 || ch.UnitsRemoved != 2 {
		t.Errorf("changes: %+v", ch)
	}
	if report.Retired != 2 {
		t.Errorf("retired %d, want 2", report.Retired)
	}

	// Chunk IDs of untouched material do not move.
	a, b := chunkKeys(t, v1), chunkKeys(t, v2)
	kept := 0
	for id, title := range a {
		if b[id] == title {
			kept++
		}
	}
	if kept != 397 {
		t.Errorf("%d chunk ids kept, want 397", kept)
	}

	p, err := Open(v2)
	if err != nil {
		t.Fatal(err)
	}
	m, err := p.Manifest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m.Spec.Version != "0.1.1" || len(m.Changelog) != 2 || m.Changelog[1].Changes == nil {
		t.Errorf("version %s, changelog %+v", m.Spec.Version, m.Changelog)
	}
	// The removed source's units are kept as history, not in force.
	k, err := p.Retrieve(ctx, "Rule 7", RetrieveOptions{Units: 3, Sources: -1, Validity: ValidityOff})
	if err != nil {
		t.Fatal(err)
	}
	if i := rankOf(k.Units, "Rule 7"); i < 0 || k.Meta(k.Units[i]).Removed == nil {
		t.Errorf("retired unit missing or not marked: %s", titles(k.Units))
	} else if !strings.Contains(k.Text(), "not in force since") {
		t.Errorf("retired unit not marked in text:\n%s", k.Text())
	}
	if k, _ := p.Retrieve(ctx, "Rule 7", RetrieveOptions{Units: 3, Sources: -1, Validity: ValidityFilter}); rankOf(k.Units, "Rule 7") >= 0 {
		t.Errorf("filter keeps the retired unit: %s", titles(k.Units))
	}
	p.Close()

	// Updating in place works too.
	if _, err := tr.Update(ctx, v2, Spec{Name: "Clerk", Role: "Service clerk"}, sources, v2); err != nil {
		t.Fatal(err)
	}
	if m, _ := mustOpen(t, v2).Manifest(ctx); m.Spec.Version != "0.1.2" {
		t.Errorf("in-place version: %s", m.Spec.Version)
	}
}

// --- 4. Backends -----------------------------------------------------------

func jobsOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var man handoffManifest
	if err := json.Unmarshal(data, &man); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{} // job id -> reply file
	for _, b := range man.Pending {
		for _, id := range b.Jobs {
			out[id] = b.Reply
		}
	}
	return out
}

var jobRE = regexp.MustCompile(`(?s)<job id="([^"]+)" title="[^"]*">\n(?:<redo>.*?</redo>\n)?(.*?)\n</job>`)

func TestHandoffBackend(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	hand := filepath.Join(dir, "handoff")
	tr := &Trainer{Backend: &HandoffBackend{Dir: hand, BatchSize: 1}}
	spec := Spec{Name: "Fina", Role: "Finance controller"}
	out := filepath.Join(dir, "fina.persona")
	sources := []Source{{Name: "policy", Text: policy}}

	_, err := tr.Train(ctx, spec, sources, out)
	var pending *PendingError
	if !errors.As(err, &pending) || !errors.Is(err, ErrPending) || pending.Jobs != 2 || pending.Batches != 2 {
		t.Fatalf("first run: %v", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("a pack was written with jobs pending")
	}
	// Answer the batches: one reply valid, one invalid.
	batches, _ := filepath.Glob(filepath.Join(hand, "pending", "*.xml"))
	if len(batches) != 2 {
		t.Fatalf("batches: %v", batches)
	}
	jobs := jobsOf(t, hand)
	for _, b := range batches {
		data, _ := os.ReadFile(b)
		if !strings.Contains(string(data), "<instructions>") {
			t.Fatalf("batch without instructions:\n%s", data)
		}
		for _, m := range jobRE.FindAllStringSubmatch(string(data), -1) {
			id, text := m[1], m[2]
			reply := `{"units":[{"kind":"rule","title":"CFO approval threshold","body":"WHEN an expense exceeds Rp 5,000,000 THEN obtain CFO approval.","tags":["approval"]}]}`
			if strings.Contains(text, "Reconcile") {
				reply = `{"units":[{"kind":"bogus","title":"","body":"x"}]}` // invalid
			}
			os.WriteFile(filepath.Join(hand, jobs[id]), []byte(`{"`+id+`":`+reply+`}`), 0o644)
		}
	}
	_, err = tr.Train(ctx, spec, sources, out)
	if !errors.As(err, &pending) || pending.Jobs != 1 || len(pending.Redo) != 1 {
		t.Fatalf("second run: %v", err)
	}
	// Redo the rejected job; the batch now carries the reason.
	jobs = jobsOf(t, hand)
	batches, _ = filepath.Glob(filepath.Join(hand, "pending", "*.xml"))
	data, _ := os.ReadFile(batches[0])
	if !strings.Contains(string(data), "<redo>") {
		t.Errorf("redo reason missing:\n%s", data)
	}
	for id, reply := range jobs {
		os.WriteFile(filepath.Join(hand, reply), []byte(`{"`+id+`":{"units":[{"kind":"procedure","title":"Month-end close","body":"1. Reconcile. 2. Accrue. 3. Lock by day 5.","tags":["close"]}]}}`), 0o644)
	}
	// Now only the core is pending.
	_, err = tr.Train(ctx, spec, sources, out)
	if !errors.As(err, &pending) || pending.Jobs != 1 {
		t.Fatalf("third run: %v", err)
	}
	for id, reply := range jobsOf(t, hand) {
		if !strings.HasPrefix(id, "core-") {
			t.Fatalf("expected the core job, got %s", id)
		}
		os.WriteFile(filepath.Join(hand, reply), []byte(`{"`+id+`":`+coreReply+`}`), 0o644)
	}
	report, err := tr.Train(ctx, spec, sources, out)
	if err != nil {
		t.Fatal(err)
	}
	if report.Units != 2 {
		t.Errorf("units: %+v", report)
	}
	if p := mustOpen(t, out); !strings.Contains(p.Core, "You are Lexa") {
		t.Errorf("core: %s", p.Core)
	}
}

func TestCacheOnlyBackend(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cache := &MemoryCache{}
	model := &countingLLM{extract: perChunkUnit}
	spec := Spec{Name: "Clerk", Role: "Service clerk"}
	sources := manySources(3, -1)
	if _, err := (&Trainer{LLM: model, Cache: cache}).Train(ctx, spec, sources, filepath.Join(dir, "a.persona")); err != nil {
		t.Fatal(err)
	}
	offline := &Trainer{Backend: CacheOnlyBackend{}, Cache: cache}
	if _, err := offline.Train(ctx, spec, sources, filepath.Join(dir, "b.persona")); err != nil {
		t.Fatalf("offline rebuild: %v", err)
	}
	if _, err := offline.Train(ctx, spec, manySources(4, -1), filepath.Join(dir, "c.persona")); !errors.Is(err, ErrPending) {
		t.Errorf("offline with new material: %v", err)
	}
}

func TestValidateHookAsksAgain(t *testing.T) {
	var calls atomic.Int64
	model := fakeLLM(func(req llm.Request) string {
		if isCore(req) {
			return coreReply
		}
		if calls.Add(1) == 1 {
			return unitsJSON(u("rule", "Penipuan", "Penipuan dipidana.", nil, nil))
		}
		return unitsJSON(u("rule", "Penipuan", "Pasal 492 UU 1/2023: penipuan dipidana.", nil, nil))
	})
	tr := &Trainer{LLM: model, Validate: func(u *Unit) error {
		if !strings.Contains(u.Body, "UU") {
			return errors.New("a rule must cite the statute")
		}
		return nil
	}}
	out := filepath.Join(t.TempDir(), "x.persona")
	if _, err := tr.Train(context.Background(), Spec{Name: "Lexa", Role: "Lawyer"}, []Source{{Name: "a", Text: "Penipuan."}}, out); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want 2 (one retry with the reason)", calls.Load())
	}
}

// --- 5. Channel failures are visible ---------------------------------------

func TestWarningsAndStrict(t *testing.T) {
	out := trainFakeWith(t, Trainer{Embedder: &fakeEmbedder{}, EmbedModel: "fake:emb"}, Spec{})
	p := mustOpen(t, out)
	p.Embedder = &fakeEmbedder{fail: errors.New("HTTP 401: invalid api key")}
	ctx := context.Background()
	k, err := p.Retrieve(ctx, "Who approves expenses?", RetrieveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(k.Units) == 0 || len(k.Warnings) != 1 || !strings.Contains(k.Warnings[0], "401") {
		t.Errorf("units %d, warnings %q", len(k.Units), k.Warnings)
	}
	if _, err := p.Retrieve(ctx, "Who approves expenses?", RetrieveOptions{Strict: true}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("strict: %v", err)
	}
}

// --- 6, 7. Citations, replacements and status markers -----------------------

var lawSpec = Spec{Name: "Lexa", Role: "Lawyer",
	Citations: []CitationPattern{{Pattern: `(?i)pasal\s+(?P<article>\d+[a-z]?)\s+(?P<doc>KUHP|UU\s+\d+/\d{4})`, Label: "Pasal {article} {doc}"}},
	Retrieve:  &RetrieveDefaults{Units: 3, Sources: -1}}

func lawLLM() *countingLLM {
	return &countingLLM{extract: func(text string) string {
		switch {
		case strings.Contains(text, "Penipuan"):
			return unitsJSON(
				u("rule", "Penipuan menurut KUHP lama", "Pasal 378 KUHP: barang siapa membujuk orang menyerahkan barang dengan tipu muslihat dipidana penjara paling lama empat tahun.", []string{"penipuan"},
					map[string]any{"valid_until": "2026-01-02"}),
				u("rule", "Tindak pidana tipu muslihat", "Pasal 492 UU 1/2023: setiap orang yang dengan rangkaian kebohongan menggerakkan orang menyerahkan barang dipidana penjara paling lama empat tahun.", []string{"kebohongan"},
					map[string]any{"valid_from": "2026-01-02"}),
				u("rule", "Penggelapan", "Pasal 372 KUHP: barang siapa memiliki barang orang lain yang ada dalam kekuasaannya dipidana.", []string{"penggelapan"},
					map[string]any{"valid_until": "2026-01-02"}),
				u("rule", "Pencurian", "Pasal 362 KUHP: barang siapa mengambil barang orang lain dipidana.", []string{"pencurian"},
					map[string]any{"valid_until": "2026-01-02"}),
				u("rule", "Pemerasan", "Pasal 368 KUHP: barang siapa memaksa orang menyerahkan barang dipidana.", []string{"pemerasan"},
					map[string]any{"valid_until": "2026-01-02"}),
			)
		case strings.Contains(text, "Kekerasan dalam"):
			return unitsJSON(
				u("rule", "Kekerasan fisik dalam rumah tangga", "Pasal 44 UU 23/2004: setiap orang yang melakukan kekerasan fisik dalam lingkup rumah tangga dipidana penjara paling lama lima tahun.", []string{"kekerasan fisik"}, nil),
			)
		case strings.Contains(text, "Penelantaran"):
			return unitsJSON(
				u("rule", "Penelantaran keluarga", "Pasal 49 UU 23/2004: setiap orang yang menelantarkan orang lain dalam lingkup keluarganya dipidana penjara paling lama tiga tahun.", []string{"penelantaran"}, nil),
			)
		case strings.Contains(text, "Hak tanggungan dan lelang"):
			return unitsJSON(
				u("rule", "Eksekusi hak tanggungan", "Kreditur pemegang hak tanggungan pertama berhak menjual objek jaminan atas kekuasaan sendiri melalui pelelangan umum.", []string{"hak tanggungan"}, nil),
				u("reference", "Rumah susun", "Rumah susun dibangun di atas tanah bersama.", []string{"rumah susun"}, nil),
				u("reference", "Bank perkreditan rakyat", "Bank perkreditan rakyat tidak menerima giro.", []string{"bank"}, nil),
				u("reference", "Sewa rumah", "Sewa rumah dibuat secara tertulis.", []string{"sewa"}, nil),
				u("reference", "Rekening bank", "Rekening bank dapat diblokir atas perintah pengadilan.", []string{"rekening"}, nil),
				u("reference", "Rumah adat", "Rumah adat dilindungi sebagai cagar budaya.", []string{"cagar budaya"}, nil),
			)
		}
		return `{"units":[]}`
	}}
}

const lawText = `# Hukum

## Penipuan

Penipuan dan penggelapan.

## KDRT

Kekerasan dalam rumah tangga.

## Penelantaran

Penelantaran keluarga.

## Jaminan

Hak tanggungan dan lelang.
`

func trainLaw(t *testing.T, spec Spec) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "lexa.persona")
	tr := &Trainer{LLM: lawLLM(), ChunkTokens: 10, Relations: []CitationRelation{
		{From: Citation{Doc: "KUHP", Article: "378"}, To: Citation{Doc: "UU 1/2023", Article: "492", Label: "Pasal 492 UU 1/2023"}},
	}}
	report, err := tr.Train(context.Background(), spec, []Source{{Name: "hukum", Text: lawText}}, out)
	if err != nil {
		t.Fatal(err)
	}
	if report.Citations < 7 {
		t.Errorf("citations: %d", report.Citations)
	}
	return out
}

func TestCitationReplacement(t *testing.T) {
	p := mustOpen(t, trainLaw(t, lawSpec))
	ctx := context.Background()
	k, err := p.Retrieve(ctx, "Pasal 378 KUHP", RetrieveOptions{AsOf: date("2026-06-01")})
	if err != nil {
		t.Fatal(err)
	}
	if i := rankOf(k.Units, "tipu muslihat"); i < 0 || i > 2 {
		t.Errorf("replacement not in the top 3: %s", titles(k.Units))
	}
	// The provision asked about stays, marked, with its replacement next.
	if rankOf(k.Units, "KUHP lama") != 0 || rankOf(k.Units, "Tindak pidana tipu muslihat") != 1 {
		t.Errorf("order: %s", titles(k.Units))
	}
	text := k.Text()
	if !strings.Contains(text, "[rule][not in force since 2026-01-02; replaced by: Pasal 492 UU 1/2023] Penipuan menurut KUHP lama") ||
		!strings.Contains(text, "kept as history") {
		t.Errorf("status markers:\n%s", text)
	}
	// In 2025 the old article applies and is not marked.
	k, _ = p.Retrieve(ctx, "Pasal 378 KUHP", RetrieveOptions{AsOf: date("2025-06-01")})
	if rankOf(k.Units, "KUHP lama") != 0 {
		t.Errorf("2025: %s", titles(k.Units))
	}
	if strings.Contains(k.Text(), "not in force since") {
		t.Errorf("2025 marks the old law stale")
	}
	// A query that finds the old article by its words also gets the new one.
	k, _ = p.Retrieve(ctx, "membujuk menyerahkan barang tipu muslihat", RetrieveOptions{AsOf: date("2026-06-01"), Validity: ValidityOff})
	if i, j := rankOf(k.Units, "KUHP lama"), rankOf(k.Units, "Tindak pidana tipu muslihat"); i < 0 || j < 0 {
		t.Errorf("replacement expansion: %s", titles(k.Units))
	}
}

func TestTextMarkersSnapshot(t *testing.T) {
	meta := `{"status":"dicabut","valid_until":"2026-01-02T00:00:00Z","replaced_by":[{"doc":"UU 1/2023","article":"415","label":"Pasal 415 UU 1/2023"}]}`
	k := &Knowledge{AsOf: date("2026-03-01"), labels: map[string]string{"not_in_force_since": "tidak berlaku sejak", "replaced_by": "pengganti", "note": "Catatan."},
		Units: []recall.Item{
			{Node: &graph.Node{ID: 1, Kind: KindRule, Title: "Persetubuhan anak", Body: "Pasal 82 UU 17/2016.", Meta: meta}},
			{Node: &graph.Node{ID: 2, Kind: KindRule, Title: "Tanpa metadata", Body: "Isi."}},
		}}
	want := "\n[rule][dicabut; tidak berlaku sejak 2026-01-02; pengganti: Pasal 415 UU 1/2023] Persetubuhan anak\nPasal 82 UU 17/2016.\n" +
		"\n[rule] Tanpa metadata\nIsi.\n\n(Catatan.)\n"
	if got := k.Text(); got != want {
		t.Errorf("Text():\n%q\nwant\n%q", got, want)
	}
}

// --- 8. Boilerplate --------------------------------------------------------

func TestBoilerplateExtractedOnce(t *testing.T) {
	header := "This answer was written before the new criminal code took effect; check the current law before relying on it."
	model := &countingLLM{extract: func(text string) string {
		if strings.Contains(text, "new criminal code") {
			return unitsJSON(u("principle", "Answers predate the new code", header, nil, nil))
		}
		return perChunkUnit(text)
	}}
	var sources []Source
	for i := 0; i < 3; i++ {
		sources = append(sources, Source{Name: fmt.Sprintf("answer%d", i), Text: fmt.Sprintf("%s\n\n## Answer\n\nRule %d: the fee is %d.\n", header, i, i)})
	}
	report, err := (&Trainer{LLM: model, ChunkTokens: 30}).Train(context.Background(), Spec{Name: "Clerk", Role: "Clerk"}, sources, filepath.Join(t.TempDir(), "x.persona"))
	if err != nil {
		t.Fatal(err)
	}
	headerCalls := 0
	for _, text := range model.texts {
		if strings.Contains(text, "new criminal code") {
			headerCalls++
		}
	}
	if headerCalls != 1 || report.Boilerplate != 2 || report.ByKind["principle"] != 1 {
		t.Errorf("header extracted %d times; report %+v", headerCalls, report)
	}
}

// --- 9. Synonyms -----------------------------------------------------------

func TestSynonymsBridgeLayTerms(t *testing.T) {
	q := "rumah KPR dilelang bank"
	spec := lawSpec
	spec.Retrieve = &RetrieveDefaults{Units: 5, Sources: -1}
	p := mustOpen(t, trainLaw(t, spec))
	k, _ := p.Retrieve(context.Background(), q, RetrieveOptions{})
	without := rankOf(k.Units, "hak tanggungan")

	spec.Retrieve = &RetrieveDefaults{Units: 5, Sources: -1, Synonyms: []SynonymRule{{Match: `(?i)\bKPR\b|dilelang`, Add: "hak tanggungan"}}}
	p = mustOpen(t, trainLaw(t, spec))
	k, _ = p.Retrieve(context.Background(), q, RetrieveOptions{})
	if i := rankOf(k.Units, "hak tanggungan"); i < 0 || i > 4 || (without >= 0 && without <= i) {
		t.Errorf("synonyms: rank %d (without: %d): %s", i, without, titles(k.Units))
	}
}

// --- 10. Siblings ----------------------------------------------------------

func TestSiblingsCoverNeighbouringArticles(t *testing.T) {
	p := mustOpen(t, trainLaw(t, lawSpec))
	ctx := context.Background()
	q := "suami melakukan kekerasan fisik"
	k, _ := p.Retrieve(ctx, q, RetrieveOptions{Units: 1})
	if rankOf(k.Units, "Kekerasan fisik") != 0 || rankOf(k.Units, "Penelantaran") >= 0 {
		t.Fatalf("baseline: %s", titles(k.Units))
	}
	k, _ = p.Retrieve(ctx, q, RetrieveOptions{Units: 1, Siblings: 2})
	if rankOf(k.Units, "Kekerasan fisik") != 0 || rankOf(k.Units, "Penelantaran") != 1 {
		t.Errorf("siblings: %s", titles(k.Units))
	}
}

// --- 11. Embedding batches -------------------------------------------------

func TestEmbedSplitsRejectedBatches(t *testing.T) {
	emb := &fakeEmbedder{maxBatch: 2}
	cache := &MemoryCache{}
	tr := Trainer{Embedder: emb, EmbedModel: "fake:emb", EmbedBatch: 10, Cache: cache}
	out := trainFakeWith(t, tr, Spec{})
	p := mustOpen(t, out)
	m, _ := p.Manifest(context.Background())
	if m.Report.Embedded != 5 || m.Report.EmbedTokens == 0 {
		t.Errorf("report: %+v", m.Report)
	}
	// A second build embeds nothing: every vector is cached.
	before := emb.texts.Load()
	trainFakeWith(t, tr, Spec{})
	if emb.texts.Load() != before {
		t.Errorf("re-embedded %d texts", emb.texts.Load()-before)
	}
}

func TestEmbedTextIncludesTagsAndCitations(t *testing.T) {
	n := &graph.Node{Kind: KindRule, Title: "T", Body: "B"}
	got := embedText(n, []string{"a", "b"}, UnitMeta{Citations: []Citation{{Doc: "UU 1/2023", Article: "1", Label: "Pasal 1 UU 1/2023"}}})
	if got != "T\nB\na, b\nPasal 1 UU 1/2023" {
		t.Errorf("embedText = %q", got)
	}
}

// --- 12. Evaluation --------------------------------------------------------

func TestEvalGoldSetsAndGate(t *testing.T) {
	ctx := context.Background()
	cases := []EvalCase{
		{Q: "Pasal 378 KUHP", Expect: []string{"empat tahun"}, Gold: []Citation{{Doc: "UU 1/2023", Article: "492"}}, Set: "tuning"},
		{Q: "kekerasan fisik", Expect: []string{"lima tahun"}, Gold: []Citation{{Doc: "UU 23/2004", Article: "44"}, {Doc: "UU 99/2099", Article: "1"}}, Set: "holdout"},
	}
	p := mustOpen(t, trainLaw(t, lawSpec))
	res, err := p.Evaluate(ctx, cases, EvalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Gold != 3 || res.GoldReach < 0.66 || res.GoldReach > 0.67 || res.Sets["tuning"].GoldReach != 1 || res.Sets["holdout"].GoldReach != 0.5 {
		t.Errorf("gold: %+v tuning %+v holdout %+v", res, res.Sets["tuning"], res.Sets["holdout"])
	}
	if len(res.Results[1].GoldMissing) != 1 {
		t.Errorf("gold missing: %+v", res.Results[1])
	}

	out := filepath.Join(t.TempDir(), "gated.persona")
	tr := &Trainer{LLM: lawLLM(), ChunkTokens: 10, Eval: cases, MinEval: &EvalGate{Set: "holdout", MinGoldReach: 0.9}}
	if _, err := tr.Train(ctx, lawSpec, []Source{{Name: "hukum", Text: lawText}}, out); err == nil || !strings.Contains(err.Error(), "gold reach") {
		t.Fatalf("gate: %v", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a pack below the gate was written")
	}
	tr.MinEval = &EvalGate{Set: "tuning", MinGoldReach: 0.9, MinCoverage: 1}
	if _, err := tr.Train(ctx, lawSpec, []Source{{Name: "hukum", Text: lawText}}, out); err != nil {
		t.Fatal(err)
	}
	m, _ := mustOpen(t, out).Manifest(ctx)
	if m.Eval == nil || m.Eval.Sets["tuning"] == nil || m.Report.Eval.Sets["holdout"] == nil {
		t.Errorf("per-set results not stored: %+v", m.Eval)
	}
}

// --- 15. Spending limit ----------------------------------------------------

func TestTrainStopsAtSpendingLimit(t *testing.T) {
	ctx := context.Background()
	model := &countingLLM{extract: perChunkUnit}
	cache := &MemoryCache{}
	price := llm.Price{Input: 1000, Output: 1000} // $0.001 per token: each chunk costs about $0.1-0.3
	tr := &Trainer{LLM: model, Cache: cache, MaxSpendUSD: 1, ExtractPrice: price, Concurrency: 4}
	spec := Spec{Name: "Clerk", Role: "Clerk"}
	_, err := tr.Train(ctx, spec, manySources(20, -1), filepath.Join(t.TempDir(), "x.persona"))
	var be *BudgetError
	if !errors.As(err, &be) || !errors.Is(err, llm.ErrBudget) || be.Remaining == 0 {
		t.Fatalf("expected a budget stop, got %v", err)
	}
	if done := cache.Len(); done == 0 || done >= 40 || int64(done) != model.calls.Load() {
		t.Errorf("cached %d replies for %d calls", done, model.calls.Load())
	}
	// A higher limit continues from the cache.
	calls := model.calls.Load()
	tr.MaxSpendUSD = 0
	if _, err := tr.Train(ctx, spec, manySources(20, -1), filepath.Join(t.TempDir(), "x.persona")); err != nil {
		t.Fatal(err)
	}
	if model.calls.Load()-calls != 40-calls {
		t.Errorf("resumed with %d calls, want %d", model.calls.Load()-calls, 40-calls)
	}
}

// --- 13. Diff --------------------------------------------------------------

func TestDiff(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	model := &countingLLM{extract: perChunkUnit}
	tr := &Trainer{LLM: model}
	spec := Spec{Name: "Clerk", Role: "Clerk"}
	a, b := filepath.Join(dir, "a.persona"), filepath.Join(dir, "b.persona")
	srcA := manySources(3, -1)
	srcA[2].Meta = map[string]string{"status": "berlaku"}
	if _, err := tr.Train(ctx, spec, srcA, a); err != nil {
		t.Fatal(err)
	}
	srcB := manySources(4, 1)[1:]
	srcB[1].Meta = map[string]string{"status": "dicabut"}
	if _, err := tr.Update(ctx, a, spec, srcB, b); err != nil {
		t.Fatal(err)
	}
	pa, pb := mustOpen(t, a), mustOpen(t, b)
	d, err := Diff(ctx, pa, pb)
	if err != nil {
		t.Fatal(err)
	}
	if d.From != "0.1.0" || d.To != "0.1.1" ||
		strings.Join(d.SourcesAdded, ",") != "doc003" || strings.Join(d.SourcesRemoved, ",") != "doc000" || strings.Join(d.SourcesChanged, ",") != "doc001" ||
		strings.Join(d.UnitsAdded, ",") != "Office 3,Rule 3" || strings.Join(d.UnitsRemoved, ",") != "Office 0,Rule 0" ||
		strings.Join(d.UnitsChanged, ",") != "Rule 1" || len(d.MetaChanged) != 2 || d.MetaChanged[0].To.Status != "dicabut" {
		t.Errorf("diff: %+v", d)
	}
	if d, _ := Diff(ctx, pb, pb); !d.Empty() {
		t.Errorf("self diff: %+v", d)
	}
}

func TestNearDuplicateMerge(t *testing.T) {
	opening := "Setiap orang yang tanpa hak atau melawan hukum memiliki, menyimpan, menguasai, atau menyediakan narkotika golongan I bukan tanaman, "
	model := &countingLLM{extract: func(string) string {
		return unitsJSON(
			u("rule", "Kepemilikan narkotika", opening+"dipidana penjara paling singkat empat tahun dan paling lama dua belas tahun.", nil, nil),
			u("rule", "Catatan kepemilikan narkotika", opening+"dipidana penjara paling singkat empat tahun dan paling lama dua belas tahun.", nil, nil),
			u("rule", "Kepemilikan narkotika lebih dari lima gram", opening+"yang beratnya melebihi lima gram, dipidana penjara seumur hidup atau paling singkat lima tahun dan paling lama dua puluh tahun serta denda maksimum ditambah sepertiga.", nil, nil),
		)
	}}
	report, err := (&Trainer{LLM: model}).Train(context.Background(), Spec{Name: "Lexa", Role: "Lawyer"},
		[]Source{{Name: "uu", Text: "Narkotika."}}, filepath.Join(t.TempDir(), "x.persona"))
	if err != nil {
		t.Fatal(err)
	}
	if report.Units != 2 || report.Merged != 1 {
		t.Errorf("units %d, merged %d; want 2 and 1 (same words merged, different substance kept)", report.Units, report.Merged)
	}
}
