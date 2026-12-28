package ai

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
)

// Embedder is a provider that makes embeddings.
type Embedder interface {
	// EmbedLimits returns the most inputs and bytes one request may carry.
	EmbedLimits() (inputs, bytes int)
	// Embed makes one request and returns one vector per input, in order.
	Embed(ctx context.Context, req EmbedRequest) ([]db.Vector, Usage, error)
}

// EmbedRequest is one embedding request.
type EmbedRequest struct {
	Model   string
	Dims    int
	Purpose Purpose
	Inputs  []string
	Key     config.Secret
}

// Purpose tells the model how a text will be used, so it can embed a search
// and the documents it searches differently.
type Purpose uint8

// The purposes.
const (
	// Document is text stored to be searched.
	Document Purpose = iota + 1
	// Query is a search for Documents.
	Query
	// Similar is text compared with text of its own kind.
	Similar
)

// Embeddings is the vectors of one Embed call, in input order, and the
// tokens it used.
type Embeddings struct {
	Vectors []db.Vector
	Usage   Usage
}

// ErrEmbed means an Embed call or its reply does not fit: no texts, more
// than AIMaxInput bytes, or vectors of the wrong count or length, not
// finite, or zero.
var ErrEmbed = errors.New("ai: bad embeddings")

// ErrNoEmbed means the client's provider makes no embeddings, or it has no
// AIEmbedModel; it matches errors.ErrUnsupported.
var ErrNoEmbed = fmt.Errorf("ai: no embeddings on this client: %w", errors.ErrUnsupported)

// Embed returns one vector per text, for purpose, from AIEmbedModel. On
// the first failure it returns no vector.
func (c *Client) Embed(ctx context.Context, purpose Purpose, texts ...string) (Embeddings, error) {
	// Check the client and the texts before anything is sent or billed.
	e, ok := c.p.(Embedder)
	if !ok || c.cfg.EmbedModel == "" {
		return Embeddings{}, ErrNoEmbed
	}

	batches, err := split(e, texts, c.cfg.MaxInput)
	if err != nil {
		return Embeddings{}, err
	}

	// Send the batches, at most EmbedParallel at once; the first failure
	// cancels the rest. Embed waits for every one.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	vecs, usages := make([][]db.Vector, len(batches)), make([]Usage, len(batches))
	sem := make(chan struct{}, c.cfg.EmbedParallel)
	var wg sync.WaitGroup
	for i, b := range batches {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}

		if ctx.Err() != nil {
			break
		}

		wg.Go(func() {
			defer func() { <-sem }()
			v, u, err := c.batch(ctx, e, purpose, b)
			if err != nil {
				cancel(err)
				return
			}

			vecs[i], usages[i] = v, u
		})
	}

	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return Embeddings{}, err
	}

	// Join them in input order.
	out := Embeddings{Vectors: make([]db.Vector, 0, len(texts))}
	for i := range batches {
		out.Vectors = append(out.Vectors, vecs[i]...)
		out.Usage = out.Usage.Add(usages[i])
	}

	return out, nil
}

// split returns texts in batches within e's limits, refusing no texts,
// more than maxInput bytes in all, or one text over a request's bytes.
func split(e Embedder, texts []string, maxInput int) ([][]string, error) {
	if len(texts) == 0 {
		return nil, fmt.Errorf("%w: no texts", ErrEmbed)
	}

	inputs, bytes := e.EmbedLimits()
	inputs = max(inputs, 1)
	var batches [][]string
	var cur []string
	size, total := 0, 0
	for _, t := range texts {
		if total += len(t); total > maxInput {
			return nil, fmt.Errorf("%w: texts over %d bytes", ErrEmbed, maxInput)
		}

		if len(t) > bytes {
			return nil, fmt.Errorf("%w: a text of %d bytes; one request takes %d", ErrEmbed, len(t), bytes)
		}

		if len(cur) == inputs || size+len(t) > bytes {
			batches, cur, size = append(batches, cur), nil, 0
		}

		cur, size = append(cur, t), size+len(t)
	}

	return append(batches, cur), nil
}

// batch sends one batch as a model call and checks its vectors.
func (c *Client) batch(ctx context.Context, e Embedder, purpose Purpose, inputs []string) ([]db.Vector, Usage, error) {
	// Pass the Call listeners and open the call's span.
	model := c.cfg.EmbedModel
	cctx, cl, err := c.obs.startCall(ctx, nil, 0, model, "embeddings", false)
	if err != nil {
		return nil, Usage{}, err
	}

	// Send it, then check what came back.
	v, u, err := e.Embed(cctx, EmbedRequest{Model: model, Dims: c.cfg.EmbedDims, Purpose: purpose, Inputs: inputs, Key: c.cfg.Key})
	if err == nil {
		err = checkVectors(v, len(inputs), c.cfg.EmbedDims)
	}

	cl.end(ctx, u, "", "", "", err)

	return v, u, err
}

// checkVectors returns ErrEmbed unless vs holds n vectors of dims each, or
// of one length when dims is 0, all finite and not zero.
func checkVectors(vs []db.Vector, n, dims int) error {
	if len(vs) != n {
		return fmt.Errorf("%w: %d vectors for %d texts", ErrEmbed, len(vs), n)
	}

	for i, v := range vs {
		want := dims
		if want == 0 {
			want = len(vs[0])
		}

		if len(v) != want || len(v) == 0 || len(v) > db.MaxDims {
			return fmt.Errorf("%w: vector %d has %d dimensions, want %d", ErrEmbed, i, len(v), want)
		}

		norm := 0.0
		for _, f := range v {
			if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
				return fmt.Errorf("%w: vector %d is not finite", ErrEmbed, i)
			}

			norm += float64(f) * float64(f)
		}

		if norm == 0 {
			return fmt.Errorf("%w: vector %d is zero", ErrEmbed, i)
		}
	}

	return nil
}
