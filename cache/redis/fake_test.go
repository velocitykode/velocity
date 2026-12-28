package redis

import (
	"bufio"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.vel.build/velocity/cache/internal/cachetest"
	"go.vel.build/velocity/internal/resp"
)

// listen starts a server on 127.0.0.1 that runs handle on each connection,
// and stops it, closing every connection, when the test ends.
func listen(t testing.TB, handle func(c net.Conn)) string {
	t.Helper()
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
				handle(c)
			})
		}
	})

	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}

		mu.Unlock()
		wg.Wait()
	})

	return ln.Addr().String()
}

// commands reads each command on c and writes what answer returns, until c
// ends.
func commands(answer func(args []string) string) func(c net.Conn) {
	return func(c net.Conn) {
		r := resp.NewReader(bufio.NewReader(c), 2<<20)
		for {
			cmd, err := r.Read()
			if err != nil {
				return
			}

			args := make([]string, len(cmd.Array))
			for i, a := range cmd.Array {
				args[i] = string(a.Str)
			}

			if _, err := io.WriteString(c, answer(args)); err != nil {
				return
			}
		}
	}
}

// fakeRedis is a server that speaks enough RESP for the redis driver, over
// a map with a fake clock.
type fakeRedis struct {
	// mu makes each command, and each transaction, atomic.
	mu sync.Mutex
	// clk is the clock.
	clk *cachetest.Clock
	// data holds each key's value and expiry.
	data map[string]fakeItem
	// queue is the transaction being built, per connection.
	queue map[net.Conn][][]string
}

// fakeItem is one key's value and expiry.
type fakeItem struct {
	v   []byte
	exp time.Time
}

// startFake starts a fakeRedis on clk and returns its address.
func startFake(t testing.TB, clk *cachetest.Clock) string {
	f := &fakeRedis{clk: clk, data: map[string]fakeItem{}, queue: map[net.Conn][][]string{}}

	return listen(t, func(c net.Conn) {
		commands(func(args []string) string { return f.answer(c, args) })(c)
	})
}

// answer runs one command for connection c.
func (f *fakeRedis) answer(c net.Conn, args []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	// Queue commands inside MULTI, and run them all at EXEC.
	q, inMulti := f.queue[c]
	switch {
	case args[0] == "MULTI":
		f.queue[c] = [][]string{}

		return "+OK\r\n"
	case args[0] == "EXEC":
		delete(f.queue, c)
		out := "*" + strconv.Itoa(len(q)) + "\r\n"
		for _, cmd := range q {
			out += f.run(cmd)
		}

		return out
	case inMulti:
		f.queue[c] = append(q, args)

		return "+QUEUED\r\n"
	}

	return f.run(args)
}

// get returns key's live item.
func (f *fakeRedis) get(key string) (fakeItem, bool) {
	it, ok := f.data[key]
	if ok && !f.clk.Now().Before(it.exp) {
		delete(f.data, key)

		return fakeItem{}, false
	}

	return it, ok
}

// run runs one command on the map.
func (f *fakeRedis) run(args []string) string {
	switch args[0] {
	case "PING":
		return "+PONG\r\n"
	case "AUTH", "SELECT":
		return "+OK\r\n"
	case "GET":
		it, ok := f.get(args[1])
		if !ok {
			return "$-1\r\n"
		}

		return string(resp.AppendBulk(nil, it.v))
	case "SET":
		// SET key value PX ms, or SET key value NX PX ms.
		ms, _ := strconv.Atoi(args[len(args)-1])
		if _, ok := f.get(args[1]); ok && args[3] == "NX" {
			return "$-1\r\n"
		}

		f.data[args[1]] = fakeItem{v: []byte(args[2]), exp: f.clk.Now().Add(time.Duration(ms) * time.Millisecond)}

		return "+OK\r\n"
	case "DEL":
		_, ok := f.get(args[1])
		delete(f.data, args[1])
		if ok {
			return ":1\r\n"
		}

		return ":0\r\n"
	case "INCR":
		// The driver always sets the key first, inside the same MULTI.
		it, _ := f.get(args[1])
		n, ok := wholeNumber(string(it.v))
		if !ok {
			return "-ERR value is not an integer or out of range\r\n"
		}

		it.v = strconv.AppendInt(nil, n+1, 10)
		f.data[args[1]] = it

		return ":" + strconv.FormatInt(n+1, 10) + "\r\n"
	}

	return "-ERR unknown command '" + args[0] + "', with args beginning with: '" + strings.Join(args[1:], "' '") + "'\r\n"
}

// wholeNumber parses s as redis reads a count: decimal, with no plus sign,
// no leading zero and no -0.
func wholeNumber(s string) (int64, bool) {
	if s == "" || s[0] == '+' || len(s) > 1 && s[0] == '0' || strings.HasPrefix(s, "-0") {
		return 0, false
	}

	n, err := strconv.ParseInt(s, 10, 64)

	return n, err == nil
}
