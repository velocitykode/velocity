package smtp

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fake is an SMTP server for the tests, on loopback, whose answers each
// test sets before it sends.
type fake struct {
	// addr is where it listens.
	addr string
	// tls is the server's TLS settings, and caFile the client's: a PEM file
	// of the certificate.
	tls    *tls.Config
	caFile string

	// mu guards opts and what it saw.
	mu sync.Mutex
	// opts are its answers; set changes them.
	opts opts
	// cmds are the commands it read, in order, AUTH data left out.
	cmds []string
	// got are the messages it took.
	got []taken
}

// opts are how a fake answers.
type opts struct {
	// implicit runs TLS from the first byte; startTLS offers STARTTLS.
	implicit, startTLS bool
	// auth is the AUTH mechanisms offered once TLS runs, such as PLAIN.
	auth string
	// size is the SIZE offered; 0 offers none.
	size int
	// The codes it answers, 0 for the usual one.
	greet, ehlo, tlsCode, authCode, mailCode, dataCode, dotCode int
	// rcpt maps an address to the code its RCPT gets.
	rcpt map[string]int
	// stall names where it stops answering: greet or dot.
	stall string
	// flood sends a reply line without end after EHLO.
	flood bool
	// hangUp closes the connection after it answers DATA.
	hangUp bool
}

// set changes f's answers for the sessions that start after it.
func (f *fake) set(change func(o *opts)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.opts)
}

// taken is one message the fake took.
type taken struct {
	// from and to are the envelope.
	from string
	to   []string
	// data is the message, LF line ends.
	data []byte
	// tls is whether the session ran TLS.
	tls bool
	// mech, user and password are how it logged in.
	mech, user, password string
}

// startFake starts a fake on loopback; it stops when t ends.
func startFake(t testing.TB) *fake {
	t.Helper()

	// Borrow httptest's certificate for example.com and 127.0.0.1.
	ts := httptest.NewUnstartedServer(nil)
	ts.StartTLS()
	cert := ts.TLS.Certificates[0]
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	ts.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	f := &fake{addr: l.Addr().String(), tls: &tls.Config{Certificates: []tls.Certificate{cert}}, caFile: caFile, opts: opts{rcpt: map[string]int{}}}
	var wg sync.WaitGroup
	t.Cleanup(func() { l.Close(); wg.Wait() })
	wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			wg.Go(func() { f.serve(c) })
		}
	})

	return f
}

// saw returns the commands the fake read.
func (f *fake) saw() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.cmds...)
}

// took returns the messages the fake took.
func (f *fake) took() []taken {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]taken(nil), f.got...)
}

// serve runs one session on c.
func (f *fake) serve(c net.Conn) {
	defer c.Close()
	f.mu.Lock()
	o := f.opts
	f.mu.Unlock()
	if o.implicit {
		c = tls.Server(c, f.tls)
	}

	// Greet, unless it stalls.
	if o.stall == "greet" {
		io.Copy(io.Discard, c)
		return
	}

	tp := textproto.NewConn(c)
	tp.PrintfLine("%d fake ESMTP", cmp.Or(o.greet, 220))
	cur := taken{tls: o.implicit}
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}

		verb, arg, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(verb)
		f.mu.Lock()
		f.cmds = append(f.cmds, verb)
		f.mu.Unlock()
		switch verb {
		case "EHLO", "HELO":
			o.hello(tp, cur.tls)
		case "STARTTLS":
			tp.PrintfLine("%d go ahead", cmp.Or(o.tlsCode, 220))
			if o.tlsCode != 0 {
				continue
			}

			tc := tls.Server(c, f.tls)
			if tc.Handshake() != nil {
				return
			}

			c, tp, cur.tls = tc, textproto.NewConn(tc), true
		case "AUTH":
			o.login(tp, arg, &cur)
		case "MAIL":
			cur.from = strings.Trim(strings.TrimPrefix(strings.Fields(arg)[0], "FROM:"), "<>")
			tp.PrintfLine("%d ok", cmp.Or(o.mailCode, 250))
		case "RCPT":
			to := strings.Trim(strings.TrimPrefix(arg, "TO:"), "<>")
			code := cmp.Or(o.rcpt[to], 250)
			if code == 250 {
				cur.to = append(cur.to, to)
			}

			tp.PrintfLine("%d rcpt", code)
		case "RSET":
			cur.from, cur.to = "", nil
			tp.PrintfLine("250 reset")
		case "DATA":
			if !f.data(o, c, tp, &cur) {
				return
			}
		case "QUIT":
			tp.PrintfLine("221 bye")
			return
		default:
			tp.PrintfLine("502 what")
		}
	}
}

// hello answers EHLO with the extensions this session has.
func (o opts) hello(tp *textproto.Conn, isTLS bool) {
	if o.ehlo != 0 {
		tp.PrintfLine("%d no", o.ehlo)
		return
	}

	if o.flood {
		tp.W.WriteString("250-")
		for range 1 << 11 {
			tp.W.WriteString(strings.Repeat("x", 1<<10))
		}

		tp.W.Flush()
		return
	}

	exts := []string{"fake"}
	if o.startTLS && !isTLS {
		exts = append(exts, "STARTTLS")
	}

	if o.auth != "" && isTLS {
		exts = append(exts, "AUTH "+o.auth)
	}

	if o.size > 0 {
		exts = append(exts, "SIZE "+strconv.Itoa(o.size))
	}

	for i, e := range exts {
		sep := "-"
		if i == len(exts)-1 {
			sep = " "
		}

		tp.PrintfLine("250%s%s", sep, e)
	}
}

// login answers AUTH PLAIN or LOGIN, keeping the user and password.
func (o opts) login(tp *textproto.Conn, arg string, cur *taken) {
	mech, initial, _ := strings.Cut(arg, " ")
	cur.mech = mech
	switch mech {
	case "PLAIN":
		b, _ := base64.StdEncoding.DecodeString(initial)
		parts := strings.Split(string(b), "\x00")
		cur.user, cur.password = parts[1], parts[2]
	case "LOGIN":
		tp.PrintfLine("334 %s", base64.StdEncoding.EncodeToString([]byte("Username:")))
		u, _ := tp.ReadLine()
		tp.PrintfLine("334 %s", base64.StdEncoding.EncodeToString([]byte("Password:")))
		p, _ := tp.ReadLine()
		ub, _ := base64.StdEncoding.DecodeString(u)
		pb, _ := base64.StdEncoding.DecodeString(p)
		cur.user, cur.password = string(ub), string(pb)
	}

	tp.PrintfLine("%d auth", cmp.Or(o.authCode, 235))
}

// data answers DATA and reads the message, and reports whether the session
// goes on.
func (f *fake) data(o opts, c net.Conn, tp *textproto.Conn, cur *taken) bool {
	tp.PrintfLine("%d send it", cmp.Or(o.dataCode, 354))
	if o.dataCode != 0 {
		return true
	}

	if o.hangUp {
		return false
	}

	data, err := tp.ReadDotBytes()
	if err != nil {
		return false
	}

	if o.stall == "dot" {
		io.Copy(io.Discard, c)
		return false
	}

	cur.data = data
	f.mu.Lock()
	f.got = append(f.got, *cur)
	f.mu.Unlock()
	tp.PrintfLine("%d taken", cmp.Or(o.dotCode, 250))

	return true
}

// dialer returns a dial func that reaches f whatever address it is given,
// so a test can name a host that is not loopback.
func (f *fake) dialer() func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, f.addr)
	}
}
