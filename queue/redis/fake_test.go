package redis

import (
	"bufio"
	"cmp"
	"io"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/internal/resp"
	"go.vel.build/velocity/queue"
)

// fake is a server that answers the driver's scripts as Redis would run
// them, over a model with a fake clock. The real server checks the Lua;
// the fake lets the driver's Go side run without one.
type fake struct {
	// addr is where it listens.
	addr string
	// mu makes each script atomic, as Redis does.
	mu sync.Mutex
	// now is the clock.
	now time.Time
	// jobs are the jobs by id; seq and fseq count ids and failures.
	jobs      map[int64]*fakeJob
	seq, fseq int64
	// reply, when set, answers every script in place of the model.
	reply string
}

// fakeJob is one job in the model.
type fakeJob struct {
	queue, name, payload, tp, ts, err string
	attempts                          int64
	// state is ready, running or failed; due is when a ready job is due or
	// a running job's lease ends; failed orders failures.
	state  string
	due    time.Time
	failed int64
}

// startFake starts a fake server, stopped when the test ends.
func startFake(t testing.TB) *fake {
	t.Helper()
	f := &fake{now: time.Unix(1e9, 0), jobs: map[int64]*fakeJob{}}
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
			wg.Go(func() {
				defer c.Close()
				f.serve(c)
			})
		}
	})

	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}

		mu.Unlock()
		wg.Wait()
	})

	f.addr = ln.Addr().String()

	return f
}

// advance moves the clock on by d.
func (f *fake) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// answerWith makes every script answer reply.
func (f *fake) answerWith(reply string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reply = reply
}

// serve answers each command on c until it ends.
func (f *fake) serve(c net.Conn) {
	r := resp.NewReader(bufio.NewReader(c), 8<<20).WithMaxArray(1 << 20)
	for {
		cmd, err := r.Read()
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

// RESP replies.
func bulk(s string) string { return string(resp.AppendBulk(nil, s)) }
func num(n int64) string   { return ":" + strconv.FormatInt(n, 10) + "\r\n" }
func array(items []string) string {
	out := "*" + strconv.Itoa(len(items)) + "\r\n"
	for _, it := range items {
		out += it
	}

	return out
}

// ms parses whole milliseconds.
func fakeMS(s string) time.Duration {
	n, _ := strconv.ParseInt(s, 10, 64)

	return time.Duration(n) * time.Millisecond
}

// answer runs one command: AUTH and SELECT, or EVAL of one of the
// driver's scripts with the prefix and its arguments.
func (f *fake) answer(args []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if args[0] != "EVAL" {
		return "+OK\r\n"
	}

	if f.reply != "" {
		return f.reply
	}

	script, a := args[1], args[4:]
	switch script {
	case pushScript:
		for i := 0; i+5 < len(a); i += 6 {
			f.seq++
			f.jobs[f.seq] = &fakeJob{queue: a[i], name: a[i+1], payload: a[i+2], tp: a[i+4], ts: a[i+5], state: "ready", due: f.now.Add(fakeMS(a[i+3]))}
		}

		return num(0)
	case claimScript:
		return f.claim(a)
	case doneScript, retryScript, failScript, putBackScript:
		return f.end(script, a)
	case countsScript:
		return f.counts()
	case failedScript:
		return f.failedList(a)
	case reviveScript:
		return f.revive(a)
	case dropScript:
		id, _ := strconv.ParseInt(a[0], 10, 64)
		if j := f.jobs[id]; j == nil || j.state != "failed" {
			return num(0)
		}

		delete(f.jobs, id)

		return num(1)
	}

	return "-ERR unknown script\r\n"
}

// claim leases up to a[0] due jobs of the queue and name pairs after it,
// oldest first.
func (f *fake) claim(a []string) string {
	n, _ := strconv.Atoi(a[0])
	leases := map[[2]string]time.Duration{}
	for i := 1; i+2 < len(a); i += 3 {
		leases[[2]string{a[i], a[i+1]}] = fakeMS(a[i+2])
	}

	var ids []int64
	for id, j := range f.jobs {
		if _, ok := leases[[2]string{j.queue, j.name}]; ok && j.state != "failed" && !j.due.After(f.now) {
			ids = append(ids, id)
		}
	}

	slices.SortFunc(ids, func(x, y int64) int { return cmp.Or(f.jobs[x].due.Compare(f.jobs[y].due), cmp.Compare(x, y)) })
	var out []string
	for _, id := range ids[:min(n, len(ids))] {
		j := f.jobs[id]
		j.state, j.due = "running", f.now.Add(leases[[2]string{j.queue, j.name}])
		j.attempts++
		clip := func(v string) string { return v[:min(len(v), queue.MaxPayload+1)] }
		out = append(out, num(id), bulk(j.queue), bulk(j.name), bulk(clip(j.payload)), num(j.attempts), bulk(clip(j.tp)), bulk(clip(j.ts)))
	}

	return array(out)
}

// end runs one of the scripts that end a claim, fenced as they are.
func (f *fake) end(script string, a []string) string {
	id, _ := strconv.ParseInt(a[0], 10, 64)
	j := f.jobs[id]
	if j == nil || j.state != "running" || strconv.FormatInt(j.attempts, 10) != a[1] {
		return num(0)
	}

	switch script {
	case doneScript:
		delete(f.jobs, id)
	case retryScript:
		j.state, j.due, j.err = "ready", f.now.Add(fakeMS(a[3])), a[4]
	case failScript:
		f.fseq++
		j.state, j.failed, j.err = "failed", f.fseq, a[3]
	default:
		j.state, j.due = "ready", f.now
		j.attempts--
	}

	return num(1)
}

// counts returns four values per queue:name with jobs.
func (f *fake) counts() string {
	by := map[string][3]int64{}
	for _, j := range f.jobs {
		c := by[j.queue+":"+j.name]
		switch j.state {
		case "ready":
			c[0]++
		case "running":
			c[1]++
		default:
			c[2]++
		}

		by[j.queue+":"+j.name] = c
	}

	var out []string
	for name, c := range by {
		out = append(out, bulk(name), num(c[0]), num(c[1]), num(c[2]))
	}

	return array(out)
}

// failedList returns the a[0] newest failed jobs, five values each.
func (f *fake) failedList(a []string) string {
	n, _ := strconv.Atoi(a[0])
	var ids []int64
	for id, j := range f.jobs {
		if j.state == "failed" {
			ids = append(ids, id)
		}
	}

	slices.SortFunc(ids, func(x, y int64) int { return cmp.Compare(f.jobs[y].failed, f.jobs[x].failed) })
	var out []string
	for _, id := range ids[:min(n, len(ids))] {
		j := f.jobs[id]
		out = append(out, num(id), bulk(j.queue), bulk(j.name), num(j.attempts), bulk(j.err))
	}

	return array(out)
}

// revive sets failed jobs due now: id a[0], or 0 for all, of name a[1].
func (f *fake) revive(a []string) string {
	id, _ := strconv.ParseInt(a[0], 10, 64)
	n := int64(0)
	for jid, j := range f.jobs {
		if j.state == "failed" && (id == 0 || jid == id) && (a[1] == "" || j.name == a[1]) {
			j.state, j.due, j.attempts, j.err = "ready", f.now, 0, ""
			n++
		}
	}

	return num(n)
}
