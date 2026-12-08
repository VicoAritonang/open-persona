package llm

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type slowClient struct{ calls atomic.Int64 }

func (c *slowClient) Complete(context.Context, Request) (Response, error) {
	c.calls.Add(1)
	time.Sleep(20 * time.Millisecond)
	return Response{Content: "ok", Usage: Usage{PromptTokens: 100, CompletionTokens: 100}}, nil
}

// Parallel calls reserve their estimate before they start, so the limit
// holds even when many are in flight at once.
func TestBudgetCountsCallsInFlight(t *testing.T) {
	inner := &slowClient{}
	b := &Budget{MaxUSD: 1}
	// Each call is estimated at 5 tokens in and 256 out: about $0.13 at
	// $500 per million tokens, so at most 7 fit in $1 at once; its actual
	// cost is $0.10.
	c := WithBudget(inner, b, Price{Input: 500, Output: 500})
	var wg sync.WaitGroup
	var refused atomic.Int64
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}})
			if errors.Is(err, ErrBudget) {
				refused.Add(1)
			} else if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := inner.calls.Load(); n < 7 || n > 9 || refused.Load() != 20-n {
		t.Errorf("%d calls made, %d refused", n, refused.Load())
	}
	if b.Spent() > 1 {
		t.Errorf("spent $%.2f over the $1 limit", b.Spent())
	}
	// Settled calls free their reservations: a sequential caller can use
	// what the estimates had held back.
	if _, err := c.Complete(context.Background(), Request{Messages: []Message{{Role: "user", Content: "hi"}}}); err != nil {
		t.Errorf("after settling: %v", err)
	}
}

func TestBudgetEmbedder(t *testing.T) {
	b := &Budget{MaxUSD: 0.001}
	e := EmbedWithBudget(embedFunc(func(texts []string) [][]float32 { return make([][]float32, len(texts)) }), b, Price{Input: 100})
	if _, err := e.Embed(context.Background(), []string{"short"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Embed(context.Background(), []string{string(make([]byte, 4000))}); !errors.Is(err, ErrBudget) {
		t.Errorf("large embed: %v", err)
	}
}

type embedFunc func([]string) [][]float32

func (f embedFunc) Embed(_ context.Context, texts []string) ([][]float32, error) {
	return f(texts), nil
}
