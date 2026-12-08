package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"go.vicoworks.com/open-persona/llm"
	"go.vicoworks.com/open-persona/persona"
)

// lawModel trains a pack with a repealed unit and its replacement, and
// answers chats with a fixed reply.
type lawModel struct{}

func (lawModel) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	switch system := req.Messages[0].Content; {
	case strings.HasPrefix(system, "You are writing the core identity"):
		return llm.Response{Content: `{"identity":"You are Lexa.","principles":[],"style":""}`}, nil
	case strings.HasPrefix(system, "You are compiling"):
		return llm.Response{Content: `{"units":[
			{"kind":"rule","title":"Child abuse (old act)","body":"Article 82 Act 17/2016: child abuse is punished.","tags":["child"],
			 "meta":{"status":"repealed","valid_until":"2026-01-02","replaced_by":[{"doc":"Law 1/2023","article":"415","label":"Article 415 Law 1/2023"}]}},
			{"kind":"rule","title":"Child abuse (new code)","body":"Article 415 Law 1/2023: child abuse is punished.","tags":["child"],
			 "meta":{"status":"in force","valid_from":"2026-01-02"}}]}`}, nil
	}
	return llm.Response{Content: "answer", Usage: llm.Usage{PromptTokens: 1000, CompletionTokens: 1000, Calls: 1}}, nil
}

type failingEmbedder struct{}

func (failingEmbedder) Embed(context.Context, []string) ([][]float32, error) {
	return nil, errors.New("HTTP 401: invalid api key")
}

type okEmbedder struct{}

func (okEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, float32(i)}
	}
	return out, nil
}

func lawServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "lexa.persona")
	spec := persona.Spec{ID: "lexa", Name: "Lexa", Role: "Lawyer", Retrieve: &persona.RetrieveDefaults{Units: 2, Sources: -1}}
	tr := &persona.Trainer{LLM: lawModel{}, Embedder: okEmbedder{}, EmbedModel: "fake:emb"}
	if _, err := tr.Train(context.Background(), spec, []persona.Source{{Name: "acts", Text: "# Child abuse\n\nChild abuse is punished.\n"}}, out); err != nil {
		t.Fatal(err)
	}
	p, err := persona.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	p.Embedder = failingEmbedder{}
	t.Cleanup(func() { p.Close() })
	srv := &Server{Personas: map[string]*persona.Persona{"lexa": p}, ChatModel: lawModel{}, Logf: func(string, ...any) {}}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

func post(t *testing.T, url, body string, out any) int {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func TestKnowledgeCarriesValidityAndWarnings(t *testing.T) {
	_, ts := lawServer(t)
	var k KnowledgeResult
	if code := post(t, ts.URL+"/v1/personas/lexa/knowledge", `{"query":"child abuse","as_of":"2026-06-01"}`, &k); code != 200 {
		t.Fatalf("status %d", code)
	}
	if len(k.Warnings) != 1 || !strings.Contains(k.Warnings[0], "401") {
		t.Errorf("warnings: %q", k.Warnings)
	}
	if k.AsOf.Format("2006-01-02") != "2026-06-01" || len(k.Units) != 2 || k.Units[0].Title != "Child abuse (new code)" {
		t.Fatalf("units: %+v", k.Units)
	}
	old := k.Units[1]
	if old.Status != "repealed" || old.ValidUntil.Format("2006-01-02") != "2026-01-02" || strings.Join(old.ReplacedBy, ",") != "Article 415 Law 1/2023" {
		t.Errorf("old unit metadata: %+v", old)
	}
	if !strings.Contains(k.Context, "[rule][repealed; not in force since 2026-01-02; replaced by: Article 415 Law 1/2023] Child abuse (old act)") {
		t.Errorf("context:\n%s", k.Context)
	}
	// An earlier date: the old act applies.
	post(t, ts.URL+"/v1/personas/lexa/knowledge", `{"query":"child abuse","as_of":"2025-06-01"}`, &k)
	if k.Units[0].Title != "Child abuse (old act)" {
		t.Errorf("2025: %+v", k.Units)
	}
	if code := post(t, ts.URL+"/v1/personas/lexa/knowledge", `{"query":"x","as_of":"June 2025"}`, nil); code != 400 {
		t.Errorf("bad as_of: %d", code)
	}
	// A client that predates the new fields still reads the answer.
	var legacy struct {
		Units []struct {
			Kind, Title, Text string
			Score             float64
		} `json:"units"`
	}
	if post(t, ts.URL+"/v1/personas/lexa/knowledge", `{"query":"child abuse"}`, &legacy); len(legacy.Units) != 2 || legacy.Units[0].Text == "" {
		t.Errorf("legacy decode: %+v", legacy)
	}
}

func TestChatStopsAtBudget(t *testing.T) {
	srv, ts := lawServer(t)
	// A chat costs $0.20 (1000 + 1000 tokens at $100 per million); after
	// one, the next call's estimate no longer fits.
	srv.Budget, srv.ChatPrice = &llm.Budget{MaxUSD: 0.2001}, llm.Price{Input: 100, Output: 100}
	body := `{"messages":[{"role":"user","content":"child abuse"}]}`
	if code := post(t, ts.URL+"/v1/personas/lexa/chat", body, nil); code != 200 {
		t.Fatalf("first chat: %d", code)
	}
	var e struct{ Code string }
	if code := post(t, ts.URL+"/v1/personas/lexa/chat", body, &e); code != 503 || e.Code != "unavailable" {
		t.Errorf("over budget: %d %+v", code, e)
	}
	if spent := srv.Budget.Spent(); spent < 0.19 || spent > 0.21 {
		t.Errorf("spent $%.3f, want $0.20", spent)
	}
}
