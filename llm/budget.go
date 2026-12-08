package llm

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// ErrBudget is returned, wrapped, by a budgeted client when a call would
// exceed its spending limit. The call is not made.
var ErrBudget = errors.New("llm: spending limit reached")

// Price is what a model costs, in US dollars per million tokens.
type Price struct {
	Input  float64 `json:"input"`
	Output float64 `json:"output"`
}

// Cost is the price of the given token counts.
func (p Price) Cost(input, output int64) float64 {
	return (float64(input)*p.Input + float64(output)*p.Output) / 1e6
}

// Budget caps spending across any number of clients, including calls that
// run in parallel. Before a call starts, its estimated cost is reserved;
// when it finishes, the reservation is replaced by the actual cost. A call
// whose estimate does not fit next to what is spent and what is in flight
// is refused with ErrBudget, so a parallel run stops cleanly at the limit
// instead of overshooting it by the calls already started.
type Budget struct {
	MaxUSD float64 // 0: no limit (the budget only counts)

	mu       sync.Mutex
	spent    float64
	reserved float64
	refused  int
}

// Spent is the actual cost of the calls that have finished.
func (b *Budget) Spent() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.spent
}

// Refused is the number of calls turned away by the limit.
func (b *Budget) Refused() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.refused
}

// Reserve sets aside estimate dollars for a call. It returns false when
// the call would exceed MaxUSD.
func (b *Budget) Reserve(estimate float64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.MaxUSD > 0 && b.spent+b.reserved+estimate > b.MaxUSD {
		b.refused++
		return false
	}
	b.reserved += estimate
	return true
}

// Settle replaces a reservation by the actual cost of the call.
func (b *Budget) Settle(reserved, actual float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserved -= reserved
	if b.reserved < 0 {
		b.reserved = 0
	}
	b.spent += actual
}

func (b *Budget) exceeded(estimate float64) error {
	return fmt.Errorf("%w (limit $%.2f, spent $%.4f, next call about $%.4f)", ErrBudget, b.MaxUSD, b.Spent(), estimate)
}

// estimateTokens approximates the token count of s (about 4 characters per token).
func estimateTokens(s string) int64 { return int64(len([]rune(s))+3) / 4 }

// budgeted is a Client (and Streamer) that charges a Budget.
type budgeted struct {
	c     Client
	b     *Budget
	price Price
}

// WithBudget wraps c so that every call is charged to b at price. A call's
// output is estimated, before it runs, as MaxTokens when set, else as long
// as its input (between 256 and 4096 tokens); the actual usage settles it.
// The result streams when c does.
func WithBudget(c Client, b *Budget, price Price) Client {
	if _, ok := c.(Streamer); ok {
		return budgetedStreamer{budgeted{c, b, price}}
	}
	return budgeted{c, b, price}
}

func (m budgeted) estimate(req Request) (in, out int64) {
	for _, msg := range req.Messages {
		in += estimateTokens(msg.Content) + 4
	}
	out = int64(req.MaxTokens)
	if out <= 0 {
		out = min(max(in, 256), 4096)
	}
	return in, out
}

func (m budgeted) run(req Request, call func() (Response, error)) (Response, error) {
	in, out := m.estimate(req)
	est := m.price.Cost(in, out)
	if !m.b.Reserve(est) {
		return Response{}, m.b.exceeded(est)
	}
	resp, err := call()
	actual := 0.0
	if err == nil {
		if resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 {
			actual = m.price.Cost(resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
		} else {
			actual = m.price.Cost(in, estimateTokens(resp.Content))
		}
	}
	m.b.Settle(est, actual)
	return resp, err
}

// Complete implements Client.
func (m budgeted) Complete(ctx context.Context, req Request) (Response, error) {
	return m.run(req, func() (Response, error) { return m.c.Complete(ctx, req) })
}

type budgetedStreamer struct{ budgeted }

// Stream implements Streamer.
func (m budgetedStreamer) Stream(ctx context.Context, req Request, onDelta func(string) error) (Response, error) {
	return m.run(req, func() (Response, error) { return m.c.(Streamer).Stream(ctx, req, onDelta) })
}

// budgetedEmbedder is an Embedder that charges a Budget.
type budgetedEmbedder struct {
	e     Embedder
	b     *Budget
	price Price
}

// EmbedWithBudget wraps e so that every call is charged to b at price
// (input tokens only, estimated from the texts).
func EmbedWithBudget(e Embedder, b *Budget, price Price) Embedder {
	return budgetedEmbedder{e, b, price}
}

// Embed implements Embedder.
func (m budgetedEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	var in int64
	for _, t := range texts {
		in += estimateTokens(t)
	}
	est := m.price.Cost(in, 0)
	if !m.b.Reserve(est) {
		return nil, m.b.exceeded(est)
	}
	vecs, err := m.e.Embed(ctx, texts)
	actual := est
	if err != nil {
		actual = 0
	}
	m.b.Settle(est, actual)
	return vecs, err
}
