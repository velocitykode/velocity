package velocity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
	"go.vel.build/velocity/log"
	"go.vel.build/velocity/web"
)

// lockedBuffer is a bytes.Buffer safe for use from several goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p to the buffer.
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

// String returns what was written so far.
func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// listenConfig is a config New builds an app from, serving on addr.
func listenConfig(addr string) any {
	return struct {
		WebAddr       string
		LogLevel      string
		CacheDriver   string
		StorageDriver string
		SessionDriver string
		AppKey        config.Secret
	}{addr, "error", "memory", "local", "cookie", config.NewSecret(crypt.NewKey())}
}

// listening is an app listening in the background.
type listening struct {
	// addr is where it listens.
	addr string
	// result gets Listen's result.
	result <-chan error
	// held gets a value when a request to /hold starts.
	held chan struct{}
	// logs gets the app's log lines, and stderr the forced exit line.
	logs, stderr *lockedBuffer
	// setups counts the runs of the app's serve setup.
	setups *atomic.Int32
	// closes gets the log lines written before the app's OnClose func ran,
	// once it runs.
	closes chan string
}

// startListen boots an app on a free port, runs Listen in the background and
// waits until it answers.
func startListen(t *testing.T, ctx context.Context) listening {
	t.Helper()

	// The app, with an address to serve on.
	s := listening{addr: freeAddr(t), held: make(chan struct{}, 1), logs: &lockedBuffer{}, stderr: &lockedBuffer{}, setups: &atomic.Int32{}, closes: make(chan string, 1)}
	app, err := New(ctx, listenConfig(s.addr))
	if err != nil {
		t.Fatal(err)
	}

	// Keep the app's log lines and the forced exit line.
	logs := log.DefaultConfig()
	logs.Format = "json"
	if app.Log, err = log.NewWriter(logs, s.logs); err != nil {
		t.Fatal(err)
	}

	old := stderr
	stderr = s.stderr
	t.Cleanup(func() { stderr = old })

	// Count the serve setup, and add a route that answers and one that holds
	// the shutdown.
	app.OnServe(func(context.Context) error {
		s.setups.Add(1)
		return nil
	})

	app.OnClose(func() error {
		s.closes <- s.logs.String()
		return nil
	})

	app.Web.Handle("GET /ping", func(w http.ResponseWriter, _ *http.Request) error { return web.JSON(w, "pong") })
	app.Web.Handle("GET /hold", func(_ http.ResponseWriter, r *http.Request) error {
		s.held <- struct{}{}
		<-r.Context().Done()

		return nil
	})

	// Listen in the background.
	result := make(chan error, 1)
	go func() { result <- app.Listen(ctx) }()
	s.result = result

	// Retry until the server answers, bounded by a deadline.
	c := &http.Client{Timeout: 10 * time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, err := c.Get("http://" + s.addr + "/ping")
		if err == nil {
			res.Body.Close()
			return s
		}

		select {
		case err := <-result:
			t.Fatalf("Listen returned %v before answering", err)
		case <-time.After(10 * time.Millisecond):
		}

		if time.Now().After(deadline) {
			t.Fatalf("server never answered: %v", err)
		}
	}
}

// hold starts a request that runs until release is called, so a shutdown
// waits for it.
func (s listening) hold(t *testing.T) (release func()) {
	t.Helper()

	// Start the request; cancelling it ends the handler.
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+s.addr+"/hold", nil)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := http.DefaultClient.Do(req); err == nil {
			res.Body.Close()
		}
	}()

	// Wait until the handler runs.
	select {
	case <-s.held:
	case <-time.After(10 * time.Second):
		t.Fatal("request never reached the handler")
	}

	return func() { cancel(); <-done }
}

// waitListen returns Listen's result, failing the test if it does not come.
func waitListen(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Listen did not return")
		return nil
	}
}

// signalSelf sends sig to the test's own process.
func signalSelf(t *testing.T, sig os.Signal) {
	t.Helper()
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}

	if err := p.Signal(sig); err != nil {
		t.Fatal(err)
	}
}

// catchSignals catches SIGINT and SIGTERM for the test, as an app's own
// handler would, so a signal Listen lets go does not end the test. It
// returns the channel they arrive on.
func catchSignals(t *testing.T) <-chan os.Signal {
	c := make(chan os.Signal, 4)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(c) })

	return c
}

// fakeExit makes exit send the code on the returned channel.
func fakeExit(t *testing.T) <-chan int {
	codes := make(chan int, 4)
	old := exit
	exit = func(code int) { codes <- code }
	t.Cleanup(func() { exit = old })

	return codes
}

// waitExit returns the exit code asked for, failing the test if it does not
// come.
func waitExit(t *testing.T, codes <-chan int) int {
	t.Helper()
	select {
	case code := <-codes:
		return code
	case <-time.After(5 * time.Second):
		t.Fatal("Listen did not end the program")
		return 0
	}
}

// shutdownLines returns the "shutting down" and "stopped" lines in the JSON
// log lines logs, as msg plus cause, joined by |.
func shutdownLines(t *testing.T, logs string) string {
	t.Helper()

	var got []string
	for line := range strings.Lines(logs) {
		var l struct {
			Msg   string `json:"msg"`
			Cause string `json:"cause"`
		}
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}

		if l.Msg == "shutting down" || l.Msg == "stopped" {
			got = append(got, strings.TrimSpace(l.Msg+" "+l.Cause))
		}
	}

	return strings.Join(got, "|")
}

// TestListen checks that Listen answers requests, returns nil once its
// context is done, and stops watching signals when it returns.
func TestListen(t *testing.T) {
	codes := fakeExit(t)
	ctx, cancel := context.WithCancel(t.Context())
	s := startListen(t, ctx)

	// Cancel: Listen returns nil, after logging the shutdown.
	cancel()
	if err := waitListen(t, s.result); err != nil {
		t.Errorf("Listen = %v, want nil", err)
	}

	if got := shutdownLines(t, s.logs.String()); got != "shutting down context done|stopped" {
		t.Errorf("shutdown lines = %q, want shutting down context done|stopped", got)
	}

	// The setup ran once.
	if n := s.setups.Load(); n != 1 {
		t.Errorf("setup ran %d times, want 1", n)
	}

	// The OnClose func ran once, after the server stopped.
	select {
	case logs := <-s.closes:
		if got := shutdownLines(t, logs); got != "shutting down context done|stopped" {
			t.Errorf("OnClose ran before the shutdown ended: lines %q", got)
		}
	default:
		t.Error("OnClose func did not run")
	}

	// A signal after Listen returned reaches the app's own handler alone.
	sigs := catchSignals(t)
	signalSelf(t, os.Interrupt)
	<-sigs
	select {
	case code := <-codes:
		t.Errorf("Listen ended the program with %d after it returned", code)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestListenSignal checks that SIGINT or SIGTERM shuts the server down and
// Listen returns nil.
func TestListenSignal(t *testing.T) {
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			// The server is answering, so Listen has caught the signals.
			s := startListen(t, t.Context())

			// Signal: Listen shuts down and returns nil.
			signalSelf(t, sig)
			if err := waitListen(t, s.result); err != nil {
				t.Errorf("Listen after %v = %v, want nil", sig, err)
			}

			// It logged the shutdown with the signal, then its end.
			want := "shutting down " + signalName(sig) + "|stopped"
			if got := shutdownLines(t, s.logs.String()); got != want {
				t.Errorf("shutdown lines = %q, want %q", got, want)
			}
		})
	}
}

// TestListenSecondSignal checks that a second signal during the shutdown
// ends the program at once with 128 plus the signal's number, even when the
// app catches the signals itself.
func TestListenSecondSignal(t *testing.T) {
	tests := []struct {
		first, second os.Signal
		want          int
	}{
		{os.Interrupt, os.Interrupt, 130},
		{os.Interrupt, syscall.SIGTERM, 143},
		{syscall.SIGTERM, os.Interrupt, 130},
		{syscall.SIGTERM, syscall.SIGTERM, 143},
	}
	for _, tt := range tests {
		t.Run(tt.first.String()+" "+tt.second.String(), func(t *testing.T) {
			// The app catches the signals too, and a request holds the shutdown.
			sigs := catchSignals(t)
			codes := fakeExit(t)
			s := startListen(t, t.Context())
			release := s.hold(t)

			// The first signal starts the shutdown, which waits on the request.
			signalSelf(t, tt.first)
			<-sigs
			select {
			case err := <-s.result:
				t.Fatalf("Listen = %v before the request ended", err)
			case <-time.After(100 * time.Millisecond):
			}

			// The second ends the program, after a line on stderr.
			signalSelf(t, tt.second)
			<-sigs
			if code := waitExit(t, codes); code != tt.want {
				t.Errorf("exit %d, want %d", code, tt.want)
			}

			want := programName() + ": " + signalName(tt.second) + " during shutdown, exiting\n"
			if got := s.stderr.String(); got != want {
				t.Errorf("stderr = %q, want %q", got, want)
			}

			// With the request done, Listen returns.
			release()
			if err := waitListen(t, s.result); err != nil {
				t.Errorf("Listen = %v, want nil", err)
			}
		})
	}
}

// TestListenSignalAfterCancel checks that once ctx is done, the first signal
// during the shutdown ends the program.
func TestListenSignalAfterCancel(t *testing.T) {
	// A request holds the shutdown.
	sigs := catchSignals(t)
	codes := fakeExit(t)
	ctx, cancel := context.WithCancel(t.Context())
	s := startListen(t, ctx)
	release := s.hold(t)

	// Cancel, then signal: the program ends.
	cancel()
	signalSelf(t, os.Interrupt)
	<-sigs
	if code := waitExit(t, codes); code != 130 {
		t.Errorf("exit %d, want 130", code)
	}

	// With the request done, Listen returns.
	release()
	if err := waitListen(t, s.result); err != nil {
		t.Errorf("Listen = %v, want nil", err)
	}
}

// TestListenCancelled checks that Listen returns the cause of a context done
// before it starts, without listening, and closes the app.
func TestListenCancelled(t *testing.T) {
	addr := freeAddr(t)
	app, err := New(t.Context(), listenConfig(addr))
	if err != nil {
		t.Fatal(err)
	}

	closes := 0
	app.OnClose(func() error { closes++; return nil })

	// Cancel before Listen: it returns the cause.
	stopped := errors.New("stopped")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(stopped)
	if err := app.Listen(ctx); !errors.Is(err, stopped) || closes != 1 {
		t.Errorf("Listen = %v, closes %d; want %v, 1", err, closes, stopped)
	}

	// The port stayed free.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port taken after Listen: %v", err)
	}
	ln.Close()
}

// TestListenPanic checks that a panic in a command Run runs still
// closes the app and then goes up as it was.
func TestListenPanic(t *testing.T) {
	app, err := New(t.Context(), listenConfig(freeAddr(t)))
	if err != nil {
		t.Fatal(err)
	}

	closes := 0
	app.OnClose(func() error { closes++; return nil })
	app.Commands(Command{Name: "boom", Run: func(context.Context, *App, Input) error { panic("job: nil map") }})
	app.args = []string{"shop", "boom"}

	func() {
		defer func() {
			if got := recover(); got != "job: nil map" {
				t.Errorf("recovered %v, want job: nil map", got)
			}
		}()
		app.Run(t.Context())
	}()

	if closes != 1 {
		t.Errorf("OnClose func ran %d times, want 1", closes)
	}
}

// TestListenWaitsForClose checks that Run returns only once the app
// is closed, even when a goroutine the command started closed it first.
func TestListenWaitsForClose(t *testing.T) {
	app, err := New(t.Context(), listenConfig(freeAddr(t)))
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	app.OnClose(func() error {
		close(started)
		<-release

		return nil
	})

	// The command's goroutine closes the app and blocks in the func.
	app.Commands(Command{Name: "job", Run: func(_ context.Context, a *App, _ Input) error {
		go a.Close()
		<-started

		return nil
	}})
	app.args = []string{"shop", "job"}
	result := make(chan error, 1)
	go func() { result <- app.Run(t.Context()) }()

	// Run waits while that Close runs.
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("Close never started")
	}

	select {
	case err := <-result:
		t.Fatalf("Listen = %v before the app closed", err)
	case <-time.After(100 * time.Millisecond):
	}

	// Once it ends, Listen returns.
	close(release)
	if err := waitListen(t, result); err != nil {
		t.Errorf("Listen = %v, want nil", err)
	}
}

// TestProgramName checks that a program name with a control character is
// quoted, so it cannot drive the terminal.
func TestProgramName(t *testing.T) {
	old := os.Args[0]
	t.Cleanup(func() { os.Args[0] = old })

	os.Args[0] = "/srv/shop"
	if got := programName(); got != "shop" {
		t.Errorf("programName = %q, want shop", got)
	}

	os.Args[0] = "/tmp/\x1b[2Japp"
	if got := programName(); got != `"\x1b[2Japp"` {
		t.Errorf("programName = %q", got)
	}
}

// TestListenSignalDuringClose checks, in a child process, that a second
// SIGINT while an OnClose func runs ends the program with 130 and the usual
// line.
func TestListenSignalDuringClose(t *testing.T) {
	// The child listens, and its OnClose func blocks until it is killed.
	if os.Getenv("VELOCITY_TEST_CHILD") == "close" {
		closeChild()
		return
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestListenSignalDuringClose$")
	cmd.Env = append(os.Environ(), "VELOCITY_TEST_CHILD=close")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	var stderr lockedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// Wait for each mark on the child's stdout, then signal it.
	lines := bufio.NewScanner(out)
	next := func(want string) {
		t.Helper()
		for lines.Scan() {
			if lines.Text() == want {
				return
			}
		}

		t.Fatalf("child never wrote %q; stderr %q", want, stderr.String())
	}

	next("serving")
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}

	next("closing")
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}

	// The child exits 130 with the line, its func cut off.
	err = cmd.Wait()
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exitErr.ExitCode() != 130 {
		t.Fatalf("child = %v, want exit 130; stderr %q", err, stderr.String())
	}

	if !strings.Contains(stderr.String(), "SIGINT during shutdown, exiting\n") {
		t.Errorf("stderr = %q, want the shutdown line", stderr.String())
	}
}

// closeChild listens until SIGINT, then blocks in an OnClose func. It writes
// serving and closing to stdout as it gets there.
func closeChild() {
	app, err := New(context.Background(), listenConfig("127.0.0.1:0"))
	if err != nil {
		os.Exit(3)
	}

	app.OnServe(func(context.Context) error {
		fmt.Println("serving")
		return nil
	})

	app.OnClose(func() error {
		fmt.Println("closing")
		select {}
	})

	app.Listen(context.Background())
	os.Exit(0)
}

// TestExit checks that Exit writes the error and exits with its code, and
// writes nothing for nil.
func TestExit(t *testing.T) {
	tests := []struct {
		err    error
		stderr string
		code   int
	}{
		{nil, "", 0},
		{errors.New("config: DB_URL: required key not set"), "config: DB_URL: required key not set\n", 1},
		{fmt.Errorf("%w: unknown command", ErrUsage), "velocity: bad usage: unknown command\n", 2},
		{errors.Join(fmt.Errorf("%w: x", ErrUsage), errors.New("files: closed")), "velocity: bad usage: x\nfiles: closed\n", 2},
	}
	for _, tt := range tests {
		codes := fakeExit(t)
		var buf lockedBuffer
		old := stderr
		stderr = &buf
		Exit(tt.err)
		stderr = old
		if got := buf.String(); got != tt.stderr {
			t.Errorf("Exit(%v) stderr = %q, want %q", tt.err, got, tt.stderr)
		}

		if code := waitExit(t, codes); code != tt.code {
			t.Errorf("Exit(%v) code = %d, want %d", tt.err, code, tt.code)
		}
	}
}
