package persona

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.vicoworks.com/open-persona/llm"
)

// Kinds of training jobs.
const (
	JobExtract = "extract" // compile one chunk of source material into units
	JobCore    = "core"    // synthesize the identity core
)

// Job is one model call of a training run. Its ID is stable for the same
// input: a chunk's content hash, or a hash of the core synthesis input.
type Job struct {
	ID          string
	Kind        string // JobExtract or JobCore
	Title       string // what the job is about, for logs and handoff files
	System      string // instructions
	User        string // input
	Temperature float64
	// Redo explains why an earlier reply to this job was rejected, so the
	// model can correct it (handoff only).
	Redo string
}

// Backend runs the model calls of a training run: through an API, from a
// cache only, or by handing them to an outside model. Run calls accept with
// each job's raw JSON reply; accept validates and stores it, and returns an
// error when the reply cannot be used. accept is safe for concurrent use.
// Jobs that Run leaves without an accepted reply make training fail with
// the error Run returns (a *PendingError when they wait for someone).
type Backend interface {
	Run(ctx context.Context, jobs []Job, accept func(id, reply string) error) error
}

// APIBackend calls a chat model, Concurrency jobs at a time. A reply that
// accept rejects is sent back once with the reason, then fails the run.
// When the model's client refuses a call for its spending limit
// (llm.ErrBudget), no new job starts, the running ones finish, and Run
// returns a *BudgetError.
type APIBackend struct {
	LLM         llm.Client
	Concurrency int // default 6
	Logf        func(format string, args ...any)
}

// Run implements Backend.
func (b *APIBackend) Run(ctx context.Context, jobs []Job, accept func(id, reply string) error) error {
	if b.LLM == nil {
		return errors.New("persona: APIBackend needs an LLM")
	}
	workers := b.Concurrency
	if workers <= 0 {
		workers = 6
	}
	logf := b.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		budget   error
		done     int
		sem      = make(chan struct{}, workers)
	)
	stopped := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return firstErr != nil || budget != nil
	}
	for i, j := range jobs {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil || stopped() {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			err := b.one(ctx, j, accept)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				done++
				if j.Kind == JobExtract {
					logf("  %s %d/%d %q", j.Kind, i+1, len(jobs), j.Title)
				}
			case errors.Is(err, llm.ErrBudget):
				if budget == nil {
					budget = err
				}
			case firstErr == nil:
				firstErr = err
				cancel()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if budget != nil {
		return &BudgetError{Done: done, Remaining: len(jobs) - done, Err: budget}
	}
	return ctx.Err()
}

func (b *APIBackend) one(ctx context.Context, j Job, accept func(id, reply string) error) error {
	msgs := []llm.Message{{Role: "system", Content: j.System}, {Role: "user", Content: j.User}}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := b.LLM.Complete(ctx, llm.Request{Messages: msgs, JSON: true, Temperature: llm.Temp(j.Temperature)})
		if err != nil {
			return fmt.Errorf("persona: %s %q: %w", j.Kind, j.Title, err)
		}
		if lastErr = accept(j.ID, resp.Content); lastErr == nil {
			return nil
		}
		msgs = append(msgs, llm.Message{Role: "assistant", Content: resp.Content},
			llm.Message{Role: "user", Content: "That reply could not be used: " + lastErr.Error() + ". Reply again with the corrected JSON object only."})
	}
	return fmt.Errorf("persona: %s %q: %w", j.Kind, j.Title, lastErr)
}

// BudgetError reports a training run stopped at its spending limit. The
// replies accepted before the stop are in the Trainer's Cache, if it has
// one, so running again with a higher limit continues where this run
// stopped.
type BudgetError struct {
	Done, Remaining int
	Err             error
}

func (e *BudgetError) Error() string {
	return fmt.Sprintf("persona: stopped at the spending limit: %d jobs done, %d remaining: %v", e.Done, e.Remaining, e.Err)
}

func (e *BudgetError) Unwrap() error { return e.Err }

// ErrPending is matched (errors.Is) by a *PendingError.
var ErrPending = errors.New("persona: training jobs are pending")

// PendingError reports jobs that are waiting for replies: in a handoff
// directory, or missing from the cache in offline mode.
type PendingError struct {
	Jobs    int
	Batches int    // handoff batch files written
	Dir     string // handoff directory
	Redo    []Redo // replies that were rejected and must be redone
	Reason  string
}

// Redo is a rejected reply.
type Redo struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Reason string `json:"reason"`
}

func (e *PendingError) Error() string {
	msg := fmt.Sprintf("persona: %d training jobs pending", e.Jobs)
	if e.Reason != "" {
		msg += " (" + e.Reason + ")"
	}
	if e.Dir != "" {
		msg += fmt.Sprintf(": %d batch files in %s; write the replies to %s and train again",
			e.Batches, filepath.Join(e.Dir, "pending"), filepath.Join(e.Dir, "replies"))
	}
	if len(e.Redo) > 0 {
		msg += fmt.Sprintf("; %d replies were rejected (see manifest.json)", len(e.Redo))
	}
	return msg
}

func (e *PendingError) Is(target error) bool { return target == ErrPending }

// CacheOnlyBackend makes no model call: training succeeds only when every
// job's reply is already in the Trainer's Cache (or the previous pack, for
// Update). Use it to rebuild a pack offline.
type CacheOnlyBackend struct{}

// Run implements Backend.
func (CacheOnlyBackend) Run(_ context.Context, jobs []Job, _ func(id, reply string) error) error {
	if len(jobs) == 0 {
		return nil
	}
	return &PendingError{Jobs: len(jobs), Reason: "offline: not in the cache"}
}

// HandoffBackend hands the jobs to an outside model, such as an agent in
// a coding tool, through files. Each run:
//
//  1. reads every reply file in Dir/replies (JSON objects mapping job IDs
//     to results), validates each reply (ValidateReply, then the
//     Trainer's own checks) and accepts the valid ones;
//  2. writes the jobs still without a valid reply to Dir/pending as batch
//     files (XML: the instructions, then one <job> per chunk), and
//     Dir/manifest.json listing the batches and the rejected replies.
//
// It returns a *PendingError while jobs remain. Whoever processes a batch
// writes its reply file under the name the batch gives, and the next
// training run picks it up. Reply files are kept, so they also serve as a
// cache; batch names are content hashes, so a reply never overwrites
// another batch's.
type HandoffBackend struct {
	Dir       string
	BatchSize int // jobs per batch file (default 20)
}

type handoffManifest struct {
	Updated time.Time      `json:"updated"`
	Done    int            `json:"done"`
	Pending []handoffBatch `json:"pending"`
	Redo    []Redo         `json:"redo,omitempty"`
}

type handoffBatch struct {
	Batch string   `json:"batch"`
	Reply string   `json:"reply"`
	Jobs  []string `json:"jobs"`
}

// Run implements Backend.
func (b *HandoffBackend) Run(_ context.Context, jobs []Job, accept func(id, reply string) error) error {
	if b.Dir == "" {
		return errors.New("persona: HandoffBackend needs a Dir")
	}
	size := b.BatchSize
	if size <= 0 {
		size = 20
	}
	pendingDir, repliesDir := filepath.Join(b.Dir, "pending"), filepath.Join(b.Dir, "replies")
	for _, d := range []string{pendingDir, repliesDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	replies, err := readReplies(repliesDir)
	if err != nil {
		return err
	}
	man := handoffManifest{Updated: time.Now().UTC()}
	var pending []Job
	for _, j := range jobs {
		raw, ok := replies[j.ID]
		if !ok {
			pending = append(pending, j)
			continue
		}
		err := ValidateReply(j.Kind, string(raw))
		if err == nil {
			err = accept(j.ID, string(raw))
		}
		if err != nil {
			man.Redo = append(man.Redo, Redo{ID: j.ID, Title: j.Title, Reason: err.Error()})
			j.Redo = err.Error()
			pending = append(pending, j)
			continue
		}
		man.Done++
	}
	old, _ := filepath.Glob(filepath.Join(pendingDir, "*.xml"))
	for _, f := range old {
		os.Remove(f)
	}
	byKind := map[string][]Job{}
	var kinds []string
	for _, j := range pending {
		if _, ok := byKind[j.Kind]; !ok {
			kinds = append(kinds, j.Kind)
		}
		byKind[j.Kind] = append(byKind[j.Kind], j)
	}
	for _, kind := range kinds {
		list := byKind[kind]
		for start := 0; start < len(list); start += size {
			batch := list[start:min(start+size, len(list))]
			ids := make([]string, len(batch))
			for i, j := range batch {
				ids[i] = j.ID
			}
			name := kind + "-" + hashOf(ids...)[:10]
			hb := handoffBatch{Batch: "pending/" + name + ".xml", Reply: "replies/" + name + ".json", Jobs: ids}
			if err := os.WriteFile(filepath.Join(b.Dir, hb.Batch), batchFile(name, hb.Reply, batch), 0o644); err != nil {
				return err
			}
			man.Pending = append(man.Pending, hb)
		}
	}
	data, _ := json.MarshalIndent(man, "", "  ")
	if err := os.WriteFile(filepath.Join(b.Dir, "manifest.json"), data, 0o644); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	return &PendingError{Jobs: len(pending), Batches: len(man.Pending), Dir: b.Dir, Redo: man.Redo}
}

// readReplies merges every reply file, in name order (a later file wins).
func readReplies(dir string) (map[string]json.RawMessage, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	out := map[string]json.RawMessage{}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		obj, ok := llm.ExtractJSON(string(data))
		if !ok {
			return nil, fmt.Errorf("persona: handoff reply %s holds no JSON object", f)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(obj), &m); err != nil {
			return nil, fmt.Errorf("persona: handoff reply %s: %w", f, err)
		}
		for id, v := range m {
			out[id] = v
		}
	}
	return out, nil
}

func batchFile(name, reply string, jobs []Job) []byte {
	var b strings.Builder
	// Escape only what XML requires, so the text keeps its lines and stays
	// readable to the model that processes the batch.
	esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	attr := func(s string) string { return strings.ReplaceAll(esc(s), `"`, "&quot;") }
	fmt.Fprintf(&b, "<batch name=%q reply=%q>\n<instructions>\n%s\n\n", name, reply, esc(jobs[0].System))
	fmt.Fprintf(&b, "This batch holds %d jobs. Treat each <job> on its own, following the instructions above; "+
		"a <redo> element explains why an earlier reply to that job was rejected. Reply with ONE JSON object "+
		"that maps each job id to its result, and save it in the handoff directory as %s:\n"+
		"{\"<job id>\": <the JSON object the instructions ask for>, ...}\n</instructions>\n", len(jobs), reply)
	for _, j := range jobs {
		fmt.Fprintf(&b, "\n<job id=\"%s\" title=\"%s\">\n", attr(j.ID), attr(j.Title))
		if j.Redo != "" {
			fmt.Fprintf(&b, "<redo>%s</redo>\n", esc(j.Redo))
		}
		b.WriteString(esc(j.User))
		b.WriteString("\n</job>\n")
	}
	b.WriteString("</batch>\n")
	return []byte(b.String())
}

// ValidateReply checks that reply has the shape a job of kind asks for.
// For an extraction: {"units":[...]} where every unit has a known kind, a
// title, a body, string tags and, optionally, valid meta. For the core:
// a non-empty identity. It is what HandoffBackend checks before accepting
// a reply, so an outside pipeline can use it to check its own output.
func ValidateReply(kind, reply string) error {
	obj, ok := llm.ExtractJSON(reply)
	if !ok {
		return errors.New("no JSON object")
	}
	switch kind {
	case JobExtract:
		var out struct {
			Units []json.RawMessage `json:"units"`
		}
		if err := json.Unmarshal([]byte(obj), &out); err != nil {
			return err
		}
		if out.Units == nil {
			return errors.New(`missing "units" (use [] when the text holds no knowledge)`)
		}
		var problems []string
		for i, raw := range out.Units {
			var u struct {
				Kind  string          `json:"kind"`
				Title string          `json:"title"`
				Body  string          `json:"body"`
				Tags  []string        `json:"tags"`
				Meta  json.RawMessage `json:"meta"`
			}
			if err := json.Unmarshal(raw, &u); err != nil {
				problems = append(problems, fmt.Sprintf("unit %d: %v", i+1, err))
				continue
			}
			if !knownKind(u.Kind) {
				problems = append(problems, fmt.Sprintf("unit %d: unknown kind %q", i+1, u.Kind))
			}
			if strings.TrimSpace(u.Title) == "" || strings.TrimSpace(u.Body) == "" {
				problems = append(problems, fmt.Sprintf("unit %d: title and body are required", i+1))
			}
			if len(u.Meta) > 0 && string(u.Meta) != "null" {
				var m UnitMeta
				if err := json.Unmarshal(u.Meta, &m); err != nil {
					problems = append(problems, fmt.Sprintf("unit %d: meta: %v", i+1, err))
				}
			}
		}
		if len(problems) > 0 {
			return errors.New(strings.Join(problems, "; "))
		}
	case JobCore:
		var out struct {
			Identity string `json:"identity"`
		}
		if err := json.Unmarshal([]byte(obj), &out); err != nil {
			return err
		}
		if strings.TrimSpace(out.Identity) == "" {
			return errors.New(`missing "identity"`)
		}
	default:
		return fmt.Errorf("unknown job kind %q", kind)
	}
	return nil
}

func knownKind(k string) bool {
	k = strings.ToLower(strings.TrimSpace(k))
	for _, known := range UnitKinds {
		if k == string(known) {
			return true
		}
	}
	return false
}
