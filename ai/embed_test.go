package ai

import (
	"context"
	"errors"
	"maps"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.vel.build/velocity/db"
	"go.vel.build/velocity/event"
)

// embedder is a fake provider that embeds each text as its length, after
// a wait, and can be told to fail or answer badly.
type embedder struct {
	fake
	inputs, bytes int
	running, peak atomic.Int32
	mu            sync.Mutex
	reqs          []EmbedRequest
	answer        func(req EmbedRequest) ([]db.Vector, error)
}

func (e *embedder) EmbedLimits() (int, int) { return e.inputs, e.bytes }

func (e *embedder) Embed(ctx context.Context, req EmbedRequest) ([]db.Vector, Usage, error) {
	// Count how many run at once.
	n := e.running.Add(1)
	defer e.running.Add(-1)
	for p := e.peak.Load(); n > p && !e.peak.CompareAndSwap(p, n); p = e.peak.Load() {
	}

	e.mu.Lock()
	e.reqs = append(e.reqs, req)
	e.mu.Unlock()

	select {
	case <-time.After(5 * time.Millisecond):
	case <-ctx.Done():
		return nil, Usage{}, ctx.Err()
	}

	if e.answer != nil {
		v, err := e.answer(req)
		return v, Usage{Input: len(req.Inputs)}, err
	}

	out := make([]db.Vector, len(req.Inputs))
	for i, t := range req.Inputs {
		out[i] = db.Vector{float32(len(t)), 1}
	}

	return out, Usage{Input: len(req.Inputs)}, nil
}

// embedRig returns a client on an embedder with the AI fields given.
func embedRig(t *testing.T, fields map[string]any, e *embedder) *rig {
	t.Helper()
	all := map[string]any{"AIEmbedModel": "emb-1"}
	maps.Copy(all, fields)

	r := newRig(t, all)
	c, err := NewClient(r.app, e)
	if err != nil {
		t.Fatal(err)
	}

	r.c = c

	return r
}

// TestEmbed splits seven texts into batches of two, sends at most three at
// once, and joins the vectors in input order.
func TestEmbed(t *testing.T) {
	e := &embedder{inputs: 2, bytes: 100}
	r := embedRig(t, map[string]any{"AIEmbedParallel": 3, "AIEmbedDims": 2}, e)
	ch := listen(r.app)
	texts := []string{"a", "bb", "ccc", "dddd", "eeeee", "ffffff", "ggggggg"}
	res, err := r.c.Embed(t.Context(), Query, texts...)
	if err != nil {
		t.Fatal(err)
	}

	for i, v := range res.Vectors {
		if v[0] != float32(len(texts[i])) {
			t.Fatalf("vector %d = %v", i, v)
		}
	}

	if len(e.reqs) != 4 || e.peak.Load() > 3 || res.Usage.Input != 7 || e.reqs[0].Model != "emb-1" || e.reqs[0].Purpose != Query || e.reqs[0].Dims != 2 {
		t.Fatalf("requests %d, peak %d, usage %+v, first %+v", len(e.reqs), e.peak.Load(), res.Usage, e.reqs[0])
	}

	if c := next[Called](t, ch); c.Operation != "embeddings" || c.Model != "emb-1" || c.Stream || c.Usage.Input == 0 || c.Owner != "" {
		t.Fatalf("called = %+v", c)
	}
}

// TestEmbedSplit checks batches cut by bytes, and the texts refused before
// anything is sent.
func TestEmbedSplit(t *testing.T) {
	e := &embedder{inputs: 10, bytes: 5}
	got, err := split(e, []string{"aa", "bb", "cc", "dddd"}, 100)
	if err != nil || len(got) != 3 || len(got[0]) != 2 || got[2][0] != "dddd" {
		t.Fatalf("split = %v, %v", got, err)
	}

	for _, tt := range []struct {
		texts []string
		max   int
		want  string
	}{{nil, 100, "no texts"}, {[]string{"aaa", "bbb"}, 5, "over 5 bytes"}, {[]string{"abcdef"}, 100, "one request takes 5"}} {
		if _, err := split(e, tt.texts, tt.max); !errors.Is(err, ErrEmbed) || !strings.Contains(err.Error(), tt.want) {
			t.Fatalf("split(%v) = %v", tt.texts, err)
		}
	}

	// A provider that names no input limit sends one text a request.
	if got, _ := split(&embedder{bytes: 10}, []string{"a", "b"}, 100); len(got) != 2 {
		t.Fatalf("no limit = %v", got)
	}
}

// TestEmbedFails checks each bad reply, the first failure stopping the
// rest, and a client without embeddings.
func TestEmbedFails(t *testing.T) {
	bad := map[string]func(EmbedRequest) ([]db.Vector, error){
		"count":  func(EmbedRequest) ([]db.Vector, error) { return []db.Vector{{1}}, nil },
		"length": func(r EmbedRequest) ([]db.Vector, error) { return []db.Vector{{1, 2}, {1}}, nil },
		"nan":    func(EmbedRequest) ([]db.Vector, error) { return []db.Vector{{float32(math.NaN())}, {1}}, nil },
		"zero":   func(EmbedRequest) ([]db.Vector, error) { return []db.Vector{{0, 0}, {1, 1}}, nil },
		"big": func(EmbedRequest) ([]db.Vector, error) {
			v := make(db.Vector, db.MaxDims+1)
			v[0] = 1
			return []db.Vector{v, v}, nil
		},
	}
	for name, answer := range bad {
		t.Run(name, func(t *testing.T) {
			r := embedRig(t, nil, &embedder{inputs: 10, bytes: 100, answer: answer})
			if res, err := r.c.Embed(t.Context(), Document, "a", "b"); !errors.Is(err, ErrEmbed) || res.Vectors != nil {
				t.Fatalf("embed = %+v, %v", res, err)
			}
		})
	}

	// Dims set: a vector of another length fails.
	r := embedRig(t, map[string]any{"AIEmbedDims": 3}, &embedder{inputs: 10, bytes: 100})
	if _, err := r.c.Embed(t.Context(), Document, "a"); !errors.Is(err, ErrEmbed) {
		t.Fatalf("dims = %v", err)
	}

	// The first failure cancels the batches after it.
	boom := errors.New("boom")
	e := &embedder{inputs: 1, bytes: 100, answer: func(EmbedRequest) ([]db.Vector, error) { return nil, boom }}
	r = embedRig(t, map[string]any{"AIEmbedParallel": 1}, e)
	if _, err := r.c.Embed(t.Context(), Document, "a", "b", "c", "d"); !errors.Is(err, boom) || len(e.reqs) != 1 {
		t.Fatalf("first failure = %v after %d requests", err, len(e.reqs))
	}

	// A Call listener's error stops a batch.
	r = embedRig(t, nil, &embedder{inputs: 10, bytes: 100})
	over := errors.New("over")
	r.app.Events(event.Before(func(context.Context, Call) error { return over }))
	if _, err := r.c.Embed(t.Context(), Document, "a"); !errors.Is(err, over) {
		t.Fatalf("listener = %v", err)
	}

	// No embedder, or no model.
	plain := newRig(t, map[string]any{"AIEmbedModel": "m"})
	if _, err := plain.c.Embed(t.Context(), Document, "a"); !errors.Is(err, ErrNoEmbed) || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("no embedder = %v", err)
	}

	r = embedRig(t, map[string]any{"AIEmbedModel": ""}, &embedder{inputs: 10, bytes: 100})
	if _, err := r.c.Embed(t.Context(), Document, "a"); !errors.Is(err, ErrNoEmbed) {
		t.Fatalf("no model = %v", err)
	}

	// Texts too big send nothing.
	e = &embedder{inputs: 10, bytes: 100}
	r = embedRig(t, map[string]any{"AIMaxInput": 2}, e)
	if _, err := r.c.Embed(t.Context(), Document, "abc"); !errors.Is(err, ErrEmbed) || len(e.reqs) != 0 {
		t.Fatalf("too big = %v", err)
	}
}

// TestEmbedCanceled checks a caller's cancel while batches wait.
func TestEmbedCanceled(t *testing.T) {
	r := embedRig(t, map[string]any{"AIEmbedParallel": 1}, &embedder{inputs: 1, bytes: 100})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(2*time.Millisecond, cancel)
	if _, err := r.c.Embed(ctx, Document, "a", "b", "c", "d", "e", "f"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled = %v", err)
	}
}
