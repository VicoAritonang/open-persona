package persona

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"go.vicoworks.com/open-persona/graph"
	"go.vicoworks.com/open-persona/internal/textutil"
	"go.vicoworks.com/open-persona/llm"
)

// embed stores a vector for every unit and source node. A vector is reused
// when the same model embedded the same text before, in the previous pack
// or in the cache; the rest is embedded in batches.
func (t *Trainer) embed(ctx context.Context, store *graph.Store, emb llm.Embedder, nodes []*graph.Node,
	tags map[*graph.Node][]string, metas map[*graph.Node]UnitMeta, prev *previousPack, report *Report) error {
	type item struct {
		n          *graph.Node
		text, hash string
	}
	var todo []item
	fromPrev := map[int64]item{} // previous node ID -> item
	cached := map[int64][]float32{}
	for _, n := range nodes {
		if n.Kind == graph.KindEntity || n.Kind == KindCore {
			continue
		}
		it := item{n: n, text: embedText(n, tags[n], metas[n])}
		it.hash = hashOf("embed", t.EmbedModel, it.text)
		if prev != nil && prev.embedModel == t.EmbedModel {
			if pid, ok := prev.vectors[it.hash]; ok {
				if _, dup := fromPrev[pid]; !dup {
					fromPrev[pid] = it
					continue
				}
			}
		}
		if t.Cache != nil {
			if data, ok, err := t.Cache.Get(ctx, "embed:"+it.hash); err != nil {
				return err
			} else if ok {
				cached[n.ID] = decodeVector(data)
				continue
			}
		}
		todo = append(todo, it)
	}
	if err := putVectors(ctx, store, cached); err != nil {
		return err
	}
	report.EmbedReused = len(cached)
	if len(fromPrev) > 0 {
		pids := make([]int64, 0, len(fromPrev))
		for pid := range fromPrev {
			pids = append(pids, pid)
		}
		for start := 0; start < len(pids); start += 2000 {
			part := pids[start:min(start+2000, len(pids))]
			got, err := prev.p.store.Vectors(ctx, part)
			if err != nil {
				return err
			}
			vecs := make(map[int64][]float32, len(part))
			for _, pid := range part {
				if v, ok := got[pid]; ok {
					vecs[fromPrev[pid].n.ID] = v
				} else {
					todo = append(todo, fromPrev[pid])
				}
			}
			if err := putVectors(ctx, store, vecs); err != nil {
				return err
			}
			report.EmbedReused += len(vecs)
		}
	}
	batch := t.EmbedBatch
	if batch <= 0 {
		batch = 96
	}
	t.logf("embedding %d texts (%d reused)", len(todo), report.EmbedReused)
	for start := 0; start < len(todo); start += batch {
		part := todo[start:min(start+batch, len(todo))]
		texts := make([]string, len(part))
		for i, it := range part {
			texts[i] = it.text
			report.EmbedTokens += int64(textutil.EstimateTokens(it.text))
		}
		vecs, err := embedSplit(ctx, emb, texts)
		if err != nil {
			return fmt.Errorf("persona: embed: %w", err)
		}
		byID := make(map[int64][]float32, len(part))
		for i, v := range vecs {
			byID[part[i].n.ID] = v
			if t.Cache != nil {
				if err := t.Cache.Put(ctx, "embed:"+part[i].hash, encodeVector(v)); err != nil {
					return err
				}
			}
		}
		if err := store.PutVectors(ctx, byID); err != nil {
			return err
		}
		report.Embedded += len(part)
		if (start/batch)%20 == 19 {
			t.logf("  embedded %d/%d", report.Embedded, len(todo))
		}
	}
	return nil
}

func putVectors(ctx context.Context, store *graph.Store, vecs map[int64][]float32) error {
	if len(vecs) == 0 {
		return nil
	}
	return store.PutVectors(ctx, vecs)
}

// embedSplit embeds texts in one request; when that fails, it splits the
// batch in half and tries each half, down to single texts, which are
// retried twice with a backoff. A provider that rejects a large request
// (size limits, a low balance) still gets the work done.
func embedSplit(ctx context.Context, emb llm.Embedder, texts []string) ([][]float32, error) {
	vecs, err := emb.Embed(ctx, texts)
	if err == nil && len(vecs) != len(texts) {
		err = fmt.Errorf("got %d vectors for %d texts", len(vecs), len(texts))
	}
	if err == nil {
		return vecs, nil
	}
	if errors.Is(err, llm.ErrBudget) || ctx.Err() != nil {
		return nil, err
	}
	if len(texts) == 1 {
		for attempt := 1; attempt <= 2; attempt++ {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
			if vecs, err = emb.Embed(ctx, texts); err == nil && len(vecs) == 1 {
				return vecs, nil
			}
		}
		return nil, err
	}
	half := len(texts) / 2
	a, err := embedSplit(ctx, emb, texts[:half])
	if err != nil {
		return nil, err
	}
	b, err := embedSplit(ctx, emb, texts[half:])
	if err != nil {
		return nil, err
	}
	return append(a, b...), nil
}

func encodeVector(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return b
}

func decodeVector(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}
