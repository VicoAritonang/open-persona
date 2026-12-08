package persona

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.vicoworks.com/open-persona/graph"
	"go.vicoworks.com/open-persona/llm"
	"go.vicoworks.com/open-persona/recall"
)

func item(title, body string, score float64) recall.Item {
	return recall.Item{Node: &graph.Node{Title: title, Body: body}, Score: score}
}

func titles(items []recall.Item) string {
	var s []string
	for _, it := range items {
		s = append(s, it.Node.Title)
	}
	return strings.Join(s, "|")
}

func TestApplyRules(t *testing.T) {
	rules, err := compileRules([]RankRule{
		{Name: "old", Match: `(?i)old law`, Except: `(?i)current law`, UnlessQuery: `(?i)\bold\b`, Factor: 0.4},
		{Name: "status", Match: `(?i)repealed`, IfQuery: `(?i)section 9`, Factor: 2.5},
	})
	if err != nil {
		t.Fatal(err)
	}
	items := []recall.Item{
		item("Theft (old law)", "Five years.", 1.0),
		item("Theft (current law)", "Five years, or a fine.", 0.8),
		item("Theft and its counterpart", "Old law 362, current law 476.", 0.7),
		item("Section 9 repealed", "Section 9 no longer applies.", 0.3),
		item("Theft (current law)", "Duplicate title.", 0.2),
		item("Another", "Five years, or a fine.", 0.1), // same opening text as the second
	}

	got := titles(applyRules(rules, "penalty for theft", items, unitMeta, time.Now()))
	if want := "Theft (current law)|Theft and its counterpart|Theft (old law)|Section 9 repealed"; got != want {
		t.Errorf("demote old law:\n got %s\nwant %s", got, want)
	}
	if got := titles(applyRules(rules, "theft under the old code", items, unitMeta, time.Now())); !strings.HasPrefix(got, "Theft (old law)|") {
		t.Errorf("unless_query should keep old law first: %s", got)
	}
	if got := titles(applyRules(rules, "is section 9 still in force", items, unitMeta, time.Now())); !strings.HasPrefix(got, "Theft (current law)|Section 9 repealed|") {
		t.Errorf("if_query should promote the status item: %s", got)
	}
	if items[0].Score != 1.0 {
		t.Error("applyRules must not change the caller's items")
	}
}

func TestCompileRulesRejectsBadRules(t *testing.T) {
	for _, r := range []RankRule{{Match: "", Factor: 1}, {MetaMatch: map[string]string{"status": "("}, Factor: 1}, {Match: "x", Factor: 0}, {Match: "(", Factor: 1}, {Match: "x", IfQuery: "[", Factor: 1}} {
		if _, err := compileRules([]RankRule{r}); err == nil {
			t.Errorf("rule %+v accepted", r)
		}
	}
	spec := Spec{Name: "X", Role: "Y", Retrieve: &RetrieveDefaults{Rules: []RankRule{{Match: "(", Factor: 1}}}}
	if err := spec.normalize(); err == nil {
		t.Error("spec with a bad rule accepted")
	}
}

// TestRetrieveAppliesPackRules trains two units that both match the query
// and checks that the pack's rule, stored in the spec, reorders them at
// runtime unless the caller opts out.
func TestRetrieveAppliesPackRules(t *testing.T) {
	model := fakeLLM(func(req llm.Request) string {
		system, user := req.Messages[0].Content, req.Messages[1].Content
		switch {
		case strings.HasPrefix(system, "You are writing the core identity"):
			return `{"identity":"You are Lexa.","principles":[],"style":""}`
		case strings.Contains(user, "Theft"):
			return `{"units":[{"kind":"rule","title":"Theft penalty (old code)","body":"WHEN theft THEN the theft penalty is five years (old code, repealed).","tags":["theft","penalty"]},
			                  {"kind":"rule","title":"Category V fine (new code)","body":"WHEN stealing THEN five years or a category V fine; this replaced the theft article.","tags":["fine"]}]}`
		}
		return `{"units":[]}`
	})
	src := "# Code\n\n## Theft\n\nTheft is punished.\n"
	out := filepath.Join(t.TempDir(), "lexa.persona")
	spec := Spec{Name: "Lexa", Role: "Lawyer", Retrieve: &RetrieveDefaults{Units: 1, Sources: -1,
		Rules: []RankRule{{Name: "old code", Match: `\(old code`, UnlessQuery: `(?i)old`, Factor: 0.1}}}}
	if _, err := (&Trainer{LLM: model, ChunkTokens: 40}).Train(context.Background(), spec, []Source{{Name: "code", Text: src}}, out); err != nil {
		t.Fatal(err)
	}
	p, err := Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := context.Background()
	k, err := p.Retrieve(ctx, "theft penalty", RetrieveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(k.Units) != 1 || !strings.Contains(k.Units[0].Node.Title, "new code") {
		t.Errorf("rule ignored: %s", titles(k.Units))
	}
	// Without rules the unit that matches the query words best comes first.
	if k, _ = p.Retrieve(ctx, "theft penalty", RetrieveOptions{NoRules: true}); len(k.Units) != 1 || !strings.Contains(k.Units[0].Node.Title, "old code") {
		t.Errorf("NoRules should give the plain ranking: %s", titles(k.Units))
	}
	if k, _ = p.Retrieve(ctx, "theft penalty in the old code", RetrieveOptions{}); !strings.Contains(k.Units[0].Node.Title, "old code") {
		t.Errorf("unless_query ignored: %s", titles(k.Units))
	}
}
