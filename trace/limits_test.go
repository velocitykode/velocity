package trace

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"go.vel.build/velocity/internal/span"
	"go.vel.build/velocity/internal/sqltext"
)

// TestAttrLimits checks that a built span keeps at most 128 attributes,
// error.type among them, and that a text value is cut to 4 KiB at a UTF-8
// boundary.
func TestAttrLimits(t *testing.T) {
	s := span.NewSink(1)
	defer s.Close()
	_, r := s.Start(t.Context(), span.Request, "", "")
	b := &builder{sql: map[sqltext.Key]sqltext.Text{}}

	// 200 pairs of an unfinished, failed app span keep 128 in all.
	var args []any
	for i := range 200 {
		args = append(args, fmt.Sprint("k", i), i)
	}

	sd := b.slot(r, 0, span.Slot{Parent: -1, Kind: span.App, Name: "many", Code: span.Failed, Args: args}, r.Base)
	if len(sd.Attrs) != 128 || !attr(sd, "velocity.span.unfinished").Bool() || attr(sd, "error.type").String() != "error" {
		t.Fatalf("kept %d attrs", len(sd.Attrs))
	}

	// A long text, a long value of another kind and a long group are cut.
	long := "a" + strings.Repeat("é", 3000)
	args = []any{"text", long, "blob", []byte(long), slog.Group("g", "x", long), "n", 7}
	sd = b.slot(r, 0, span.Slot{Parent: -1, Kind: span.Model, Name: "chat m", Done: true, Args: args}, r.Base)
	for _, k := range []string{"text", "blob", "g"} {
		v := attr(sd, k)
		if v.Kind() != slog.KindString || len(v.String()) > 4096+3 || !strings.HasSuffix(v.String(), "...") || !utf8.ValidString(v.String()) {
			t.Fatalf("%s kept %d bytes of %v", k, len(v.String()), v.Kind())
		}
	}

	if attr(sd, "n").Int64() != 7 {
		t.Fatalf("attrs = %v", sd.Attrs)
	}

	// Bytes that start no rune are cut, stepping back no further than a
	// rune's length.
	if got := cut(strings.Repeat("\x80", 5000), 4096); len(got) != 4093+3 {
		t.Fatalf("cut to %d bytes", len(got))
	}

	// A root's long request id is cut too.
	tr, c := newTracer(t, all())
	_, root := tr.sink.Start(t.Context(), span.Request, "", "")
	root.Method, root.Path, root.RequestID = "GET", "/"+strings.Repeat("p", 5000), strings.Repeat("r", 5000)
	tr.sink.Finish(root, 200, span.OK)
	tr.Close()

	got := c.got()[0]
	if len(attr(got, "velocity.request_id").String()) > 4096+3 || len(attr(got, "url.path").String()) > 2048 {
		t.Fatalf("root attrs %d and %d bytes", len(attr(got, "velocity.request_id").String()), len(attr(got, "url.path").String()))
	}
}

// TestSQLLimit checks that a statement over 8 KiB is not kept in the SQL
// cache, and that its text in a span is cut like any value.
func TestSQLLimit(t *testing.T) {
	s := span.NewSink(1)
	defer s.Close()
	_, r := s.Start(t.Context(), span.Request, "", "")
	b := &builder{sql: map[sqltext.Key]sqltext.Text{}}

	q := "SELECT " + strings.Repeat("a, ", 3000) + "b FROM t"
	sd := b.slot(r, 0, span.Slot{Parent: -1, Kind: span.DB, Name: q, Detail: "postgres", Done: true}, r.Base)
	if len(b.sql) != 0 {
		t.Fatal("cached a statement over 8 KiB")
	}

	if text := attr(sd, "db.query.text").String(); len(text) > 4096+3 || !strings.HasPrefix(text, "SELECT a, a") {
		t.Fatalf("db.query.text kept %d bytes", len(text))
	}

	// A statement of 8 KiB is kept.
	b.cleanSQL(strings.Repeat("x", 8<<10), "sqlite")
	if len(b.sql) != 1 {
		t.Fatal("did not cache a statement of 8 KiB")
	}
}

// TestExportApart checks that the queue of ended traces is drained while
// an export stalls, and that a batch past the four waiting for the
// exporter is dropped and counted as lost.
func TestExportApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// An exporter that stalls until released. Each step lets the last
		// trace's batch leave the builder, between two drains.
		release := make(chan struct{})
		free := sync.OnceFunc(func() { close(release) })
		step := batchWait + 3*drainEvery/2
		tr := start(all(), exporterFunc(func(context.Context, []SpanData) error {
			<-release
			return nil
		}), false)
		defer tr.Close()
		defer free()

		// The first batch stalls in the exporter; the queue still drains.
		request(tr, "a", 200, span.OK, nil)
		time.Sleep(step + drainEvery)
		for range 10 {
			request(tr, "b", 200, span.OK, nil)
		}

		time.Sleep(2 * drainEvery)
		if n := len(tr.sink.Queue); n != 0 {
			t.Fatalf("%d traces left in the queue while the export stalls", n)
		}

		// The batch of b and three of c wait; two more are dropped.
		for range 5 {
			time.Sleep(step)
			request(tr, "c", 200, span.OK, nil)
		}

		time.Sleep(step)
		if lost := tr.counts().Lost; lost != 2 {
			t.Fatalf("lost %d, want 2", lost)
		}

		// Released, the rest is sent.
		free()
		if err := tr.Close(); err == nil {
			t.Fatal("Close did not report the lost traces")
		}

		if s := tr.counts(); s.Sent != 1+10+3 {
			t.Fatalf("sent %d traces", s.Sent)
		}
	})
}

// TestExportStalledAtClose checks that Close does not wait past its limit
// on a full hand-off to an exporter that ignores its context: the last
// batch is lost.
func TestExportStalledAtClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		free := sync.OnceFunc(func() { close(release) })
		defer free()
		tr := start(all(), exporterFunc(func(context.Context, []SpanData) error {
			<-release
			return nil
		}), false)

		// One batch stalls, four wait, and one is left at Close.
		for range 5 {
			request(tr, "a", 200, span.OK, nil)
			time.Sleep(batchWait + 3*drainEvery/2)
		}

		request(tr, "last", 200, span.OK, nil)
		begin := time.Now()
		tr.Close()
		if took := time.Since(begin); took != closeWait+closeGrace {
			t.Fatalf("Close took %v", took)
		}

		free()
		<-tr.done
		if s := tr.counts(); s.Lost != 1 || s.Sent != 5 {
			t.Fatalf("stats %+v", s)
		}
	})
}

// TestExportSplit checks that the OTLP exporter posts no request over
// 4 MiB: a batch past it is split, and a span over it alone is dropped.
func TestExportSplit(t *testing.T) {
	// A collector that keeps each request's size and span count.
	var mu sync.Mutex
	var sizes, counts []int
	refuse := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if refuse {
			w.WriteHeader(http.StatusBadRequest)
		}

		sizes = append(sizes, len(body))
		counts = append(counts, len(readRequest(t, body).spans))
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.Endpoint = srv.URL
	o := newOTLP(cfg)

	// Ten spans of 1 MiB each, and one of 5 MiB among them.
	mib := strings.Repeat("x", 1<<20)
	var spans []SpanData
	for i := range 10 {
		spans = append(spans, SpanData{Name: fmt.Sprint("s", i), Attrs: []slog.Attr{slog.String("v", mib)}})
	}

	spans = append(spans[:5], append([]SpanData{{Name: "huge", Attrs: []slog.Attr{slog.String("v", strings.Repeat("x", 5<<20))}}}, spans[5:]...)...)
	if err := o.Export(t.Context(), spans); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	total := 0
	for i, n := range sizes {
		if n > 4<<20 {
			t.Fatalf("request %d is %d bytes", i, n)
		}

		total += counts[i]
	}

	if len(sizes) < 3 || total != 10 {
		t.Fatalf("%d requests carried %d spans", len(sizes), total)
	}

	// The buffer does not keep the memory of a big batch.
	if c := cap(o.buf.Body()); c > 4<<20 {
		t.Fatalf("buffer keeps %d bytes", c)
	}

	// The tracer counts the dropped span as lost.
	tr := &Tracer{exp: o}
	tr.oversized()
	tr.oversized()
	if s := tr.totals; s.Lost != 1 {
		t.Fatalf("lost = %d", s.Lost)
	}

	// A run the estimate let through is still split, if it encodes past
	// 4 MiB.
	sizes = nil
	mu.Unlock()
	if err := o.export(t.Context(), spans); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	for i, n := range sizes {
		if n > 4<<20 {
			t.Fatalf("split request %d is %d bytes", i, n)
		}
	}

	// A refused first part ends the export; the rest is not posted.
	refuse, sizes = true, nil
	mu.Unlock()
	err := o.Export(t.Context(), spans)
	mu.Lock()
	if !isRefused(err) || len(sizes) != 1 {
		t.Fatalf("Export = %v after %d requests", err, len(sizes))
	}

	// The same holds for the halves of a split run.
	mu.Unlock()
	err = o.export(t.Context(), spans)
	mu.Lock()
	if !isRefused(err) {
		t.Fatalf("export = %v", err)
	}
}
