package mcp

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.vel.build/velocity"
	"go.vel.build/velocity/ai"
)

// helperEnv names the mode the test binary, run again, serves in.
const helperEnv = "MCP_TEST_HELPER"

// TestMain runs the test binary as a stdio server when helperEnv is set.
func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		os.Exit(helper(mode))
	}

	os.Exit(m.Run())
}

// helper serves on stdin and stdout as mode says.
func helper(mode string) int {
	ctx := context.Background()
	switch mode {
	case "stubborn":
		// Ignore stdin's end and SIGTERM: only SIGKILL ends it.
		signal.Ignore(syscall.SIGTERM)
		time.Sleep(time.Hour)

		return 0
	case "wrapper":
		// Start a child, name its pid on stderr, and wait like a wrapper.
		child := exec.Command("sleep", "31.4159")
		if err := child.Start(); err != nil {
			return 1
		}

		fmt.Fprintf(os.Stderr, "child %d\n", child.Process.Pid)
		_ = child.Wait()

		return 0
	case "orphan":
		// Start a child, name its pid on stderr, and exit at once, as a
		// wrapper whose input ended does.
		child := exec.Command("sleep", "27.1828")
		if err := child.Start(); err != nil {
			return 1
		}

		fmt.Fprintf(os.Stderr, "child %d\n", child.Process.Pid)

		return 0
	case "oldstdio":
		// A legacy server: discover is unknown, initialize is logged on
		// stderr, a list is empty.
		r := bufio.NewReader(os.Stdin)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return 0
			}

			var m struct {
				ID     jsontext.Value `json:"id"`
				Method string         `json:"method"`
				Params jsontext.Value `json:"params"`
			}
			_ = json.Unmarshal([]byte(line), &m)
			switch m.Method {
			case "server/discover":
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"no"}}`+"\n", m.ID)
			case "initialize":
				fmt.Fprintf(os.Stderr, "initialize %s\n", m.Params)
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{}}}`+"\n", m.ID)
			case "tools/list":
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"tools":[]}}`+"\n", m.ID)
			}
		}
	case "silent":
		// Read every line and never answer.
		r := bufio.NewReader(os.Stdin)
		for {
			if _, err := r.ReadString('\n'); err != nil {
				return 0
			}
		}
	case "drip":
		// Answer the first request after five progress notices, 100ms
		// apart.
		r := bufio.NewReader(os.Stdin)
		line, _ := r.ReadString('\n')
		id := strings.TrimSuffix(strings.SplitN(strings.SplitN(line, `"id":`, 2)[1], ",", 2)[0], "}")
		for i := range 5 {
			time.Sleep(100 * time.Millisecond)
			fmt.Printf(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":%s,"progress":%d}}`+"\n", id, i)
		}

		fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)
		_, _ = r.ReadString('\n')

		return 0
	case "flood":
		// Answer the first request with 200 notices first.
		r := bufio.NewReader(os.Stdin)
		line, _ := r.ReadString('\n')
		id := strings.TrimSuffix(strings.SplitN(strings.SplitN(line, `"id":`, 2)[1], ",", 2)[0], "}")
		for i := range 200 {
			fmt.Printf(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":%s,"progress":%d}}`+"\n", id, i)
		}

		fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", id)
		_, _ = r.ReadString('\n')

		return 0
	}

	app, err := velocity.New(ctx, struct {
		CacheDriver, StorageDriver, StorageDir string
		MCPRate                                int
		LogStack                               []string
	}{"memory", "local", os.TempDir(), 0, []string{"stderr"}})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 1
	}

	s, _ := Open(ctx, app)
	envTool := Tool{Name: "env", Run: func(context.Context, ai.ToolCall) (any, error) {
		var keys []string
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			keys = append(keys, k)
		}

		slices.Sort(keys)

		return strings.Join(keys, ","), nil
	}}
	slow := Tool{Name: "slow", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
		<-ctx.Done()

		return nil, ctx.Err()
	}}
	exit := Tool{Name: "exit", Run: func(context.Context, ai.ToolCall) (any, error) {
		os.Exit(3)

		return nil, nil
	}}
	touch := Tool{Name: "touch", Run: func(ctx context.Context, _ ai.ToolCall) (any, error) {
		return "ok", s.Changed(ctx, nil, KindTool)
	}}
	_ = s.Tools(Func("echo", "", echo), progressTool, envTool, slow, exit, touch)

	// Noise: a stderr line, a long one, a stdout line that is not
	// JSON-RPC, and a request of the server's own.
	fmt.Fprintln(os.Stderr, "starting \u202eup")
	fmt.Fprintln(os.Stderr, strings.Repeat("e", 5000))
	fmt.Println("not json")
	fmt.Println(strings.Repeat("x", 5<<20))
	fmt.Println(`{"jsonrpc":"2.0","id":"p","method":"ping"}`)
	fmt.Println(`{"jsonrpc":"2.0","id":"q","method":"roots/list"}`)
	fmt.Println(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":999}}`)
	fmt.Println(`{"jsonrpc":"2.0","method":"notifications/message","params":{}}`)

	_ = s.Stdio(ctx, os.Stdin, os.Stdout)

	return 0
}

// spawn returns a client of the test binary run as a server in mode.
func spawn(t *testing.T, mode string, opts ...ConnectOption) (*Client, *lines) {
	t.Helper()
	_, logs, open := clientApp(t, nil)
	c, err := open("", append([]ConnectOption{Over(Stdio(os.Args[0], []string{"-test.run=^$"}, helperEnv+"="+mode))}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return c, logs
}

func TestStdioClient(t *testing.T) {
	c, logs := spawn(t, "server")
	ctx := t.Context()

	// Calls route by id; progress by its token.
	tools, err := c.Tools(ctx)
	if err != nil || len(tools) != 6 {
		t.Fatalf("tools = %d %v", len(tools), err)
	}

	r, err := c.Call(ctx, "echo", map[string]string{"text": "hi"})
	if err != nil || !strings.Contains(string(r.Structured), `"hi"`) {
		t.Fatalf("echo = %+v %v", r, err)
	}

	var notes []ProgressNote
	if _, err := c.Call(ctx, "prog", nil, OnProgress(func(n ProgressNote) { notes = append(notes, n) })); err != nil || len(notes) == 0 {
		t.Fatalf("progress = %v %v", notes, err)
	}

	// The server's environment holds only PATH, HOME and what Stdio named.
	if r, err := c.Call(ctx, "env", nil); err != nil || r.Content[0].Text != `"HOME,MCP_TEST_HELPER,PATH"` {
		t.Fatalf("env = %+v %v", r, err)
	}

	// A listen gets its changes by its subscription id.
	lctx, cancel := context.WithCancel(ctx)
	changes := make(chan Change, 1)
	go func() {
		for ch, err := range c.Listen(lctx, Filter{Tools: true}) {
			if err == nil {
				changes <- ch
			}
		}
	}()

	for len(changes) == 0 {
		if _, err := c.Call(ctx, "touch", nil); err != nil {
			t.Fatal(err)
		}

		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	if ch := <-changes; ch.Kind != KindTool {
		t.Fatalf("change = %+v", ch)
	}

	// A call that runs past its ctx is cancelled.
	sctx, scancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer scancel()
	if _, err := c.Call(sctx, "slow", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow = %v", err)
	}

	// The server exiting fails the call in flight and every later one.
	if _, err := c.Call(ctx, "exit", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("exit = %v", err)
	}

	if _, err := c.Call(ctx, "echo", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("after exit = %v", err)
	}

	for _, want := range []string{"starting up", "over 4 KiB", "not JSON-RPC", "over MaxResult"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q: %s", want, logs)
		}
	}
}

func TestStdioTransport(t *testing.T) {
	ctx := t.Context()

	// A process that cannot start.
	bad := Stdio("/nonexistent/mcp-server", nil)
	for _, err := range bad.Send(ctx, Outgoing{Method: "tools/list"}) {
		if err == nil || !strings.Contains(err.Error(), "start") {
			t.Fatalf("start = %v", err)
		}
	}

	if err := bad.Close(); err != nil {
		t.Fatal(err)
	}

	// A call that falls 64 messages behind fails.
	flood := Stdio(os.Args[0], []string{"-test.run=^$"}, helperEnv+"=flood")
	defer flood.Close()
	var err error
	for _, e := range flood.Send(ctx, Outgoing{Method: "tools/list"}) {
		time.Sleep(20 * time.Millisecond)
		if e != nil {
			err = e
		}
	}

	if !errors.Is(err, errCallBehind) {
		t.Fatalf("flood = %v", err)
	}

	// A server that ignores its input's end and SIGTERM is killed, after
	// a grace each.
	stub := Stdio(os.Args[0], []string{"-test.run=^$"}, helperEnv+"=stubborn").(*process)
	stub.bind(binding{cfg: ClientConfig{Grace: 50 * time.Millisecond, MaxResult: MaxReply}})
	for range stub.Send(ctx, Outgoing{Method: "notifications/initialized"}) {
	}

	start := time.Now()
	if err := stub.Close(); err != nil || time.Since(start) < 100*time.Millisecond {
		t.Fatalf("close = %v after %v", err, time.Since(start))
	}

	// After Close nothing goes; params that do not encode never go.
	for _, err := range stub.Send(ctx, Outgoing{Method: "tools/list"}) {
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("after close = %v", err)
		}
	}

	fresh := Stdio(os.Args[0], []string{"-test.run=^$"}, helperEnv+"=server")
	defer fresh.Close()
	for _, m := range []string{"tools/list", "notifications/x"} {
		for _, err := range fresh.Send(ctx, Outgoing{Method: m, Params: make(chan int)}) {
			if err == nil {
				t.Fatalf("%s: params that do not encode went", m)
			}
		}
	}

	if fresh.Close() != nil || (&process{}).Close() != nil {
		t.Fatal("close")
	}

	var p process
	p.logf("no log")
	_ = jsontext.Value(nil)
}
