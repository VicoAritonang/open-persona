package persona

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"unicode"

	"go.vicoworks.com/open-persona/internal/textutil"
	"go.vicoworks.com/open-persona/llm"
)

// EvalCase is one held-out question with the facts a good answer needs.
type EvalCase struct {
	Q string `json:"q"`
	// Expect lists strings that must reach the prompt (and, when answers
	// are scored, the answer). "a|b" accepts either. Matching ignores case,
	// spaces and punctuation, so "Rp 25.000.000" matches "Rp25.000.000".
	Expect []string `json:"expect"`
	// Gold lists the provisions a correct answer rests on. "Gold reach" is
	// the share of them that reach the context, cited by a retrieved unit
	// or written in its text: the measure that tells a retrieval miss from
	// an answering mistake.
	Gold []Citation `json:"gold,omitempty"`
	// Set names the question set the case belongs to, such as "tuning" or
	// "holdout"; results are also reported per set.
	Set string `json:"set,omitempty"`
}

// EvalOptions tunes Evaluate.
type EvalOptions struct {
	Retrieve RetrieveOptions
	// Chat, when set, also answers every question as the persona and checks
	// the expected strings in the answer. One chat call per question.
	Chat llm.Client
	// Concurrency is the number of questions scored in parallel (default 4).
	Concurrency int
}

// EvalCaseResult is the outcome of one question.
type EvalCaseResult struct {
	Q             string   `json:"q"`
	Set           string   `json:"set,omitempty"`
	Missing       []string `json:"missing,omitempty"`      // expected strings not in the retrieved knowledge
	GoldMissing   []string `json:"gold_missing,omitempty"` // gold provisions that did not reach the context
	TopUnits      []string `json:"top_units,omitempty"`
	Answer        string   `json:"answer,omitempty"`
	AnswerMissing []string `json:"answer_missing,omitempty"`
}

// EvalResult scores a pack against a question set.
type EvalResult struct {
	Cases    int     `json:"cases"`
	Passed   int     `json:"passed"`   // questions whose every expected string was retrieved
	Coverage float64 `json:"coverage"` // share of all expected strings that were retrieved

	// Gold is the number of gold provisions over all questions, GoldReach
	// the share of them that reached the context.
	Gold      int     `json:"gold,omitempty"`
	GoldReach float64 `json:"gold_reach,omitempty"`

	Answered       bool      `json:"answered,omitempty"`
	AnswerPassed   int       `json:"answer_passed,omitempty"`
	AnswerCoverage float64   `json:"answer_coverage,omitempty"`
	Usage          llm.Usage `json:"usage,omitzero"`

	// Sets holds the same figures per named question set.
	Sets map[string]*EvalSummary `json:"sets,omitempty"`

	Results []EvalCaseResult `json:"results"`
}

// EvalSummary is an EvalResult without the per-question detail.
type EvalSummary struct {
	Cases          int                     `json:"cases"`
	Passed         int                     `json:"passed"`
	Coverage       float64                 `json:"coverage"`
	Gold           int                     `json:"gold,omitempty"`
	GoldReach      float64                 `json:"gold_reach,omitempty"`
	AnswerPassed   int                     `json:"answer_passed,omitempty"`
	AnswerCoverage float64                 `json:"answer_coverage,omitempty"`
	Sets           map[string]*EvalSummary `json:"sets,omitempty"`
}

// Summary drops the per-question detail.
func (r *EvalResult) Summary() *EvalSummary {
	return &EvalSummary{Cases: r.Cases, Passed: r.Passed, Coverage: r.Coverage, Gold: r.Gold, GoldReach: r.GoldReach,
		AnswerPassed: r.AnswerPassed, AnswerCoverage: r.AnswerCoverage, Sets: r.Sets}
}

// summarize scores a group of questions.
func summarize(cases []EvalCase, results []EvalCaseResult, answered bool) *EvalSummary {
	sum := &EvalSummary{Cases: len(cases)}
	var expected, found, answerFound, gold, reached int
	for i, c := range cases {
		r := results[i]
		expected += len(c.Expect)
		found += len(c.Expect) - len(r.Missing)
		if len(r.Missing) == 0 {
			sum.Passed++
		}
		gold += len(c.Gold)
		reached += len(c.Gold) - len(r.GoldMissing)
		if answered {
			answerFound += len(c.Expect) - len(r.AnswerMissing)
			if len(r.AnswerMissing) == 0 {
				sum.AnswerPassed++
			}
		}
	}
	if expected > 0 {
		sum.Coverage = float64(found) / float64(expected)
		if answered {
			sum.AnswerCoverage = float64(answerFound) / float64(expected)
		}
	}
	sum.Gold = gold
	if gold > 0 {
		sum.GoldReach = float64(reached) / float64(gold)
	}
	return sum
}

// EvalGate is a quality bar a pack must clear before it is written
// (Trainer.MinEval). Thresholds are shares between 0 and 1; 0 skips one.
type EvalGate struct {
	// Set is the question set the gate looks at ("" = every question).
	Set          string  `json:"set,omitempty"`
	MinCoverage  float64 `json:"min_coverage,omitempty"`   // expected facts in context
	MinPassed    float64 `json:"min_passed,omitempty"`     // questions with every fact in context
	MinGoldReach float64 `json:"min_gold_reach,omitempty"` // gold provisions in context
	// NoRegression also fails when coverage or gold reach falls below the
	// previous pack's (Trainer.Update).
	NoRegression bool `json:"no_regression,omitempty"`
}

func (g *EvalGate) pick(r *EvalResult) *EvalSummary {
	if g.Set == "" {
		return r.Summary()
	}
	return r.Sets[g.Set]
}

// check returns an error when res does not clear the gate.
func (g *EvalGate) check(res, before *EvalResult) error {
	if g == nil {
		return nil
	}
	s := g.pick(res)
	if s == nil || s.Cases == 0 {
		return fmt.Errorf("persona: eval gate: no questions in set %q", g.Set)
	}
	var fails []string
	if g.MinCoverage > 0 && s.Coverage < g.MinCoverage {
		fails = append(fails, fmt.Sprintf("coverage %.3f < %.3f", s.Coverage, g.MinCoverage))
	}
	if passed := float64(s.Passed) / float64(s.Cases); g.MinPassed > 0 && passed < g.MinPassed {
		fails = append(fails, fmt.Sprintf("passed %.3f < %.3f", passed, g.MinPassed))
	}
	if g.MinGoldReach > 0 && s.GoldReach < g.MinGoldReach {
		fails = append(fails, fmt.Sprintf("gold reach %.3f < %.3f", s.GoldReach, g.MinGoldReach))
	}
	if g.NoRegression && before != nil {
		if b := g.pick(before); b != nil && b.Cases > 0 {
			const eps = 1e-9
			if s.Coverage < b.Coverage-eps {
				fails = append(fails, fmt.Sprintf("coverage %.3f below the previous pack's %.3f", s.Coverage, b.Coverage))
			}
			if s.GoldReach < b.GoldReach-eps {
				fails = append(fails, fmt.Sprintf("gold reach %.3f below the previous pack's %.3f", s.GoldReach, b.GoldReach))
			}
		}
	}
	if len(fails) > 0 {
		name := g.Set
		if name == "" {
			name = "all questions"
		}
		return fmt.Errorf("persona: eval gate (%s): %s", name, strings.Join(fails, "; "))
	}
	return nil
}

// Evaluate measures whether the knowledge a question needs reaches the
// prompt. Retrieval needs no LLM (only a query embedding when the pack has
// vectors), so scoring a question set is close to free; opt.Chat adds an
// end-to-end check of the answers at one chat call per question.
func (p *Persona) Evaluate(ctx context.Context, cases []EvalCase, opt EvalOptions) (*EvalResult, error) {
	workers := opt.Concurrency
	if workers <= 0 {
		workers = 4
	}
	res := &EvalResult{Cases: len(cases), Answered: opt.Chat != nil, Results: make([]EvalCaseResult, len(cases))}
	meter := llm.NewMeter(opt.Chat)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		sem      = make(chan struct{}, workers)
	)
	for i, c := range cases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r, err := p.evalOne(ctx, c, opt, meter)
			mu.Lock()
			defer mu.Unlock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			res.Results[i] = r
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	all := summarize(cases, res.Results, res.Answered)
	res.Passed, res.Coverage, res.Gold, res.GoldReach = all.Passed, all.Coverage, all.Gold, all.GoldReach
	res.AnswerPassed, res.AnswerCoverage = all.AnswerPassed, all.AnswerCoverage
	bySet := map[string][]int{}
	for i, c := range cases {
		if c.Set != "" {
			bySet[c.Set] = append(bySet[c.Set], i)
		}
	}
	for name, idx := range bySet {
		cs, rs := make([]EvalCase, len(idx)), make([]EvalCaseResult, len(idx))
		for j, i := range idx {
			cs[j], rs[j] = cases[i], res.Results[i]
		}
		if res.Sets == nil {
			res.Sets = map[string]*EvalSummary{}
		}
		res.Sets[name] = summarize(cs, rs, res.Answered)
	}
	if opt.Chat != nil {
		res.Usage = meter.Usage()
	}
	return res, nil
}

func (p *Persona) evalOne(ctx context.Context, c EvalCase, opt EvalOptions, chat llm.Client) (EvalCaseResult, error) {
	r := EvalCaseResult{Q: c.Q, Set: c.Set}
	k, err := p.Retrieve(ctx, c.Q, opt.Retrieve)
	if err != nil {
		return r, err
	}
	var text strings.Builder
	cited := map[string]bool{}
	for i, it := range k.Units {
		text.WriteString(it.Node.Title + "\n" + it.Node.Body + "\n")
		if i < 3 {
			r.TopUnits = append(r.TopUnits, it.Node.Title)
		}
		for _, cit := range k.Meta(it).Citations {
			cited[cit.Key()] = true
		}
	}
	for _, it := range k.Sources {
		text.WriteString(textutil.Truncate(it.Node.Body, 2400) + "\n")
	}
	r.Missing = missing(text.String(), c.Expect)
	if len(c.Gold) > 0 {
		if p.Citations != nil {
			for _, cit := range p.Citations.Parse(text.String()) {
				cited[cit.Key()] = true
			}
		}
		hay := squash(text.String())
		for _, g := range c.Gold {
			label := squash(g.String())
			if (g.Key() != "" && cited[g.Key()]) || (label != "" && strings.Contains(hay, label)) {
				continue
			}
			r.GoldMissing = append(r.GoldMissing, g.String())
		}
	}
	if opt.Chat != nil {
		resp, err := chat.Complete(ctx, llm.Request{
			Messages:    []llm.Message{{Role: "system", Content: p.SystemPrompt(k)}, {Role: "user", Content: c.Q}},
			Temperature: llm.Temp(0),
		})
		if err != nil {
			return r, err
		}
		r.Answer = resp.Content
		r.AnswerMissing = missing(resp.Content, c.Expect)
	}
	return r, nil
}

// missing returns the expectations that do not occur in text.
func missing(text string, expect []string) []string {
	hay := squash(text)
	var out []string
	for _, e := range expect {
		ok := false
		for _, alt := range strings.Split(e, "|") {
			if a := squash(alt); a != "" && strings.Contains(hay, a) {
				ok = true
				break
			}
		}
		if !ok {
			out = append(out, e)
		}
	}
	return out
}

// squash lowercases s and keeps only letters, digits and "%".
func squash(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '%' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
