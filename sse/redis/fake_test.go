package redis_test

import (
	"bufio"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/internal/resp"
)

// fake is a server that answers the driver's stream commands as Redis
// would, over one stream per key in memory. The real server checks the
// driver against Redis itself; the fake lets its Go side run without one,
// and answers what a test sets in place of any command.
type fake struct {
	// addr is where it listens.
	addr string
	// mu guards the rest; cond wakes a blocked XREAD.
	mu   sync.Mutex
	cond *sync.Cond
	// streams are the entries by key, oldest first; last is the last id's
	// millisecond and sequence.
	streams map[string][]entry
	lastMS  int64
	lastSeq int64
	// replies, when set for a command, answer its next calls in order in
	// place of the model; an empty one leaves that call to the model.
	replies map[string][]string
	// block caps the wait of XREAD BLOCK.
	block time.Duration
}

// entry is one stream entry.
type entry struct {
	ms, seq int64
	fields  []string
}

// id returns the entry's id.
func (e entry) id() string { return strconv.FormatInt(e.ms, 10) + "-" + strconv.FormatInt(e.seq, 10) }

// startFake starts a fake server, stopped when the test ends.
func startFake(t testing.TB) *fake {
	t.Helper()

	f := &fake{streams: map[string][]entry{}, replies: map[string][]string{}, block: time.Second}
	f.cond = sync.NewCond(&f.mu)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			wg.Go(func() { f.serve(c) })
		}
	})

	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
		f.mu.Lock()
		f.cond.Broadcast()
		f.mu.Unlock()
		wg.Wait()
	})

	f.addr = ln.Addr().String()

	return f
}

// set makes the fake answer the next calls of command name with the raw
// replies rs, "" for the model's own.
func (f *fake) set(name string, rs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.replies[name] = rs
}

// serve answers the commands on c until it closes.
func (f *fake) serve(c net.Conn) {
	defer c.Close()

	br := bufio.NewReader(c)
	rd := resp.NewReader(br, 1<<20)
	for {
		cmd, err := rd.Read()
		if err != nil {
			return
		}

		args := make([]string, len(cmd.Array))
		for i, a := range cmd.Array {
			args[i] = string(a.Str)
		}

		if _, err := io.WriteString(c, f.answer(args)); err != nil {
			return
		}
	}
}

// answer runs one command and returns its raw reply.
func (f *fake) answer(args []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	name := strings.ToUpper(args[0])
	if rs := f.replies[name]; len(rs) > 0 {
		f.replies[name] = rs[1:]
		if rs[0] != "" {
			return rs[0]
		}
	}

	switch name {
	case "AUTH", "SELECT":
		return "+OK\r\n"
	case "XADD":
		return f.xadd(args)
	case "XREVRANGE":
		es := f.streams[args[1]]
		if len(es) == 0 {
			return "*0\r\n"
		}

		return list(es[len(es)-1:])
	case "XRANGE":
		return f.xrange(args)
	case "XREAD":
		return f.xread(args)
	}

	return "-ERR unknown command\r\n"
}

// xadd adds an entry at the server's time, after trimming by MINID:
// XADD key MINID ~ ms * field value ...
func (f *fake) xadd(args []string) string {
	key := args[1]
	minMS, _ := strconv.ParseInt(args[4], 10, 64)
	ms := time.Now().UnixMilli()
	seq := int64(0)
	if ms <= f.lastMS {
		ms, seq = f.lastMS, f.lastSeq+1
	}

	f.lastMS, f.lastSeq = ms, seq
	var kept []entry
	for _, e := range f.streams[key] {
		if e.ms >= minMS {
			kept = append(kept, e)
		}
	}

	e := entry{ms: ms, seq: seq, fields: args[6:]}
	f.streams[key] = append(kept, e)
	f.cond.Broadcast()

	return bulk(e.id())
}

// xrange answers XRANGE key start end [COUNT n]: start is an id, ( and an
// id for after it, or -; end is an id or +.
func (f *fake) xrange(args []string) string {
	start, end := args[2], args[3]
	n := len(f.streams[args[1]])
	if len(args) == 6 {
		n, _ = strconv.Atoi(args[5])
	}

	var out []entry
	for _, e := range f.streams[args[1]] {
		after, ok := strings.CutPrefix(start, "(")
		switch {
		case len(out) == n:
		case start == "-", ok && less(after, e.id()), !ok && !less(e.id(), start) && (end == "+" || !less(end, e.id())):
			out = append(out, e)
		}
	}

	return list(out)
}

// xread answers XREAD COUNT n BLOCK ms STREAMS key id, waiting up to its
// block for an entry after id, or nil.
func (f *fake) xread(args []string) string {
	n, _ := strconv.Atoi(args[2])
	key, after := args[6], args[7]
	until := time.Now().Add(f.block)
	for {
		var out []entry
		for _, e := range f.streams[key] {
			if less(after, e.id()) && len(out) < n {
				out = append(out, e)
			}
		}

		if len(out) > 0 {
			return "*1\r\n*2\r\n" + bulk(key) + list(out)
		}

		if time.Now().After(until) {
			return "*-1\r\n"
		}

		t := time.AfterFunc(10*time.Millisecond, func() {
			f.mu.Lock()
			f.cond.Broadcast()
			f.mu.Unlock()
		})
		f.cond.Wait()
		t.Stop()
	}
}

// less reports whether id a is before id b.
func less(a, b string) bool {
	ams, aseq, _ := strings.Cut(a, "-")
	bms, bseq, _ := strings.Cut(b, "-")
	am, _ := strconv.ParseInt(ams, 10, 64)
	bm, _ := strconv.ParseInt(bms, 10, 64)
	as, _ := strconv.ParseInt(aseq, 10, 64)
	bs, _ := strconv.ParseInt(bseq, 10, 64)

	return am < bm || am == bm && as < bs
}

// list returns entries as an array of [id, [field, value, ...]].
func list(es []entry) string {
	var b strings.Builder
	b.WriteString("*" + strconv.Itoa(len(es)) + "\r\n")
	for _, e := range es {
		b.WriteString("*2\r\n" + bulk(e.id()) + "*" + strconv.Itoa(len(e.fields)) + "\r\n")
		for _, f := range e.fields {
			b.WriteString(bulk(f))
		}
	}

	return b.String()
}

// bulk returns s as a bulk string.
func bulk(s string) string { return "$" + strconv.Itoa(len(s)) + "\r\n" + s + "\r\n" }
