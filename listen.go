package velocity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"

	"go.vel.build/velocity/log"
)

// ErrUsage is the error, wrapped, for program arguments the app cannot run,
// such as an unknown command. Exit ends the program with 2 for it. A command
// the code declares badly, such as one without Run, is not a usage error: it
// exits 1.
var ErrUsage = errors.New("velocity: bad usage")

// Exit writes err to stderr and ends the program: 0 for nil, 2 for ErrUsage
// and 1 for any other.
func Exit(err error) {
	if err != nil {
		fmt.Fprintln(stderr, err)
	}

	exit(exitCode(err))
}

// exitCode is the program's exit code for err.
func exitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, ErrUsage):
		return 2
	default:
		return 1
	}
}

// exit ends the program with a code. Tests replace it.
var exit = os.Exit

// commandOut gets what a command reports, and stderr Exit's error, the usage
// and the line before a forced exit. Tests replace them.
var (
	commandOut io.Writer = os.Stdout
	stderr     io.Writer = os.Stderr
)

// Run runs the command the program's arguments name, or with none serves
// as Listen does; then it closes the app. With -h it writes the usage to
// stderr and returns nil. With bad arguments it writes the usage and returns
// the error, wrapping ErrUsage, for Exit to print. SIGINT or SIGTERM ends the
// command or the server; a signal once the shutdown has started ends the
// program at once with 130 or 143.
func (a *App) Run(ctx context.Context) error {
	// Find the command the arguments name; with none, serve.
	run, err := a.parse()
	if run == nil && err == nil {
		return a.Listen(ctx)
	}

	// Help, bad usage and the command each end the app.
	return a.watched(ctx, func(ctx context.Context) error {
		switch {
		case errors.Is(err, errHelp):
			return nil
		case err != nil:
			return err
		}

		return run(ctx)
	})
}

// Listen serves until ctx is done or the first SIGINT or SIGTERM, then
// closes the app. A signal once the shutdown has started ends the program at
// once with 130 or 143.
func (a *App) Listen(ctx context.Context) error {
	return a.watched(ctx, a.Serve)
}

// watched runs f with a context the first SIGINT or SIGTERM cancels, then
// closes the app and waits until it is closed.
func (a *App) watched(ctx context.Context, f func(context.Context) error) (err error) {
	// Catch SIGINT and SIGTERM until the app is closed.
	ctx, w := a.watch(ctx)

	// Close the app however this returns, still watching, and wait until it
	// is closed, as another Close may have started first.
	defer func() {
		// Once ctx is done the watcher logs the shutdown; log its end after.
		if ctx.Err() != nil {
			<-w.shutting
			a.Log.Info(ctx, "stopped")
		}

		err = errors.Join(err, a.Close())
		<-a.Done()
		w.stop()
	}()

	return f(ctx)
}

// watch returns a context the first SIGINT or SIGTERM cancels, and the
// watcher that cancels it.
func (a *App) watch(ctx context.Context) (context.Context, *watcher) {
	// Catch the signals.
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)

	// Watch them while the app runs.
	ctx, cancel := context.WithCancel(ctx)
	w := &watcher{log: a.Log, sigs: sigs, done: make(chan struct{}), shutting: make(chan struct{}), cancel: cancel}
	w.wg.Go(func() { w.watch(ctx) })

	return ctx, w
}

// watcher watches the signals while the app runs.
type watcher struct {
	// log gets the line that says the shutdown started.
	log *log.Logger
	// sigs gets SIGINT and SIGTERM.
	sigs chan os.Signal
	// done is closed when the app is closed.
	done chan struct{}
	// cancel ends the context the app runs with.
	cancel context.CancelFunc
	// wg waits for watch.
	wg sync.WaitGroup
	// shutting is closed once the watcher has logged that the shutdown
	// started.
	shutting chan struct{}
}

// stop ends watch, waits for it, and lets the signals go.
func (w *watcher) stop() {
	close(w.done)
	w.wg.Wait()
	w.cancel()
	signal.Stop(w.sigs)
}

// watch cancels ctx on the first signal. Once ctx is done, a signal ends the
// program. It returns when done is closed.
func (w *watcher) watch(ctx context.Context) {
	// The first signal starts the shutdown, as does the end of ctx.
	cause := "context done"
	select {
	case sig := <-w.sigs:
		cause = signalName(sig)
	case <-ctx.Done():
	case <-w.done:
		return
	}

	w.log.Info(ctx, "shutting down", "cause", cause)
	close(w.shutting)
	w.cancel()

	// A signal during the shutdown ends the program.
	select {
	case sig := <-w.sigs:
		fmt.Fprintf(stderr, "%s: %s during shutdown, exiting\n", programName(), signalName(sig))
		exit(128 + int(sig.(syscall.Signal)))
	case <-w.done:
	}
}

// signalName is the name of sig, SIGINT or SIGTERM.
func signalName(sig os.Signal) string {
	if sig == syscall.SIGTERM {
		return "SIGTERM"
	}

	return "SIGINT"
}

// programName is the program's name, quoted when it holds a character that
// could drive the terminal.
func programName() string {
	name := filepath.Base(os.Args[0])
	if strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(name)
	}

	return name
}
