// Package page is the server side of the Inertia.js protocol: a handler
// returns a page component and its props, and the Inertia browser client
// renders it.
//
//	pages, err := page.New(page.Config{Root: root, Manifest: "public/build/meta.json", Entry: "resources/js/app.tsx", AssetsURL: "/build"})
//	r.Use(pages.Middleware)
//	r.Handle("GET /users/{id}", func(w http.ResponseWriter, req *http.Request) error {
//		return pages.Render(w, req, "Users/Show", page.Props{"user": u})
//	})
//
// A first visit gets the root HTML page with the page object in a
// <script type="application/json"> element; an Inertia visit gets the page
// object as JSON. A partial reload reads at most 64 names and 2048 bytes from
// each of X-Inertia-Partial-Data and X-Inertia-Partial-Except and ignores
// the rest. A dotted name such as auth.user selects or leaves out a nested
// key of a prop's JSON object.
package page

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"go.vel.build/velocity/internal/httphead"
	"go.vel.build/velocity/internal/jsonwire"
	"go.vel.build/velocity/internal/probe"
	"go.vel.build/velocity/web"
)

// The Inertia protocol headers.
const (
	headerInertia          = "X-Inertia"
	headerVersion          = "X-Inertia-Version"
	headerLocation         = "X-Inertia-Location"
	headerRedirect         = "X-Inertia-Redirect"
	headerPartialComponent = "X-Inertia-Partial-Component"
	headerPartialData      = "X-Inertia-Partial-Data"
	headerPartialExcept    = "X-Inertia-Partial-Except"
)

// The caps on what a partial reload header is read for.
const (
	// maxNames is the most names read from one partial header.
	maxNames = 64
	// maxNamesLen is the most bytes read from one partial header.
	maxNamesLen = 2048
	// maxLevels is the most levels of a dotted name; each one decodes the
	// prop's JSON again.
	maxLevels = 8
)

// maxPooled is the largest buffer put back in the pool.
const maxPooled = 64 << 10

// Props is a page's props by name.
type Props map[string]any

// Config is the engine's settings.
type Config struct {
	// Root is the root HTML page as html/template text, run once in New. It
	// holds {{.Assets}}, the asset tags, and {{.Page}}, the page, once each.
	Root string
	// RootID is the id of the element the client mounts on. Empty means "app".
	RootID string
	// Manifest is the path to the Bun build metafile. Empty means no asset
	// tags.
	Manifest string
	// FS is where Manifest is read from, such as an embed.FS that holds the
	// build. Nil means the disk.
	FS fs.FS
	// Entry is the metafile entry point the page loads, such as
	// "resources/js/app.tsx". Required when Manifest is set.
	Entry string
	// AssetsURL is the URL path of the built files, such as "/build". Empty
	// means "/".
	AssetsURL string
	// Version is the asset version. Empty means a hash of the Manifest file,
	// or "1" without one.
	Version string
	// Shared is props every page gets, fixed at New and encoded once.
	Shared Props
	// PerRequest returns props every rendered page gets. A page's own prop
	// wins over one of the same name from PerRequest, which wins over
	// Shared.
	PerRequest func(r *http.Request) (Props, error)
	// Nonce returns the request's CSP nonce for the asset tags and inline
	// script. Nil means web.Nonce. A value that is not empty or a CSP nonce
	// fails the render.
	Nonce func(r *http.Request) string
	// AllowedHosts are hosts Location may send a client to besides the
	// request's own.
	AllowedHosts []string
}

// DefaultConfig returns the mount element app and the built files at /, with
// no Root: the app sets it.
func DefaultConfig() Config { return Config{RootID: "app", AssetsURL: "/"} }

// Engine renders pages. It is fixed after New and safe for concurrent use.
type Engine struct {
	// root is the executed Root, split around the nonces and the page object.
	root []piece
	// version is the asset version.
	version string
	// tail ends the page object: its version field and the closing brace.
	tail []byte
	// shared is the fixed Shared props, sorted by name.
	shared []entry
	// perRequest and nonce are from the Config.
	perRequest func(r *http.Request) (Props, error)
	nonce      func(r *http.Request) string
	// allowedHosts are the extra hosts Location may send a client to.
	allowedHosts []string
}

// piece is a part of the root HTML page: text, or the place of a nonce
// attribute or of the page object.
type piece struct {
	text []byte
	kind pieceKind
}

// pieceKind says what a piece is.
type pieceKind uint8

// The kinds of piece.
const (
	pieceText pieceKind = iota
	pieceNonce
	pieceJSON
)

// New builds an engine from cfg, reading Root and Manifest once.
func New(cfg Config) (*Engine, error) {
	// Read the asset tags and the version from the metafile.
	assets, sum, err := readManifest(cfg)
	if err != nil {
		return nil, err
	}

	version := cmp.Or(cfg.Version, sum, "1")
	if !validHeader(version) {
		return nil, errors.New("page: Version has a control byte")
	}

	// Run Root once and split it around the nonces and the page object.
	root, err := parseRoot(cfg, assets)
	if err != nil {
		return nil, err
	}

	// Encode the fixed shared props once.
	shared, err := encodeShared(cfg.Shared)
	if err != nil {
		return nil, err
	}

	// Take web's nonce unless the app brings its own.
	nonce := cfg.Nonce
	if nonce == nil {
		nonce = webNonce
	}

	// Close the page object with its version.
	tail := append([]byte(`,"version":`), appendString(nil, version)...)
	tail = append(tail, '}')

	e := &Engine{
		root:         root,
		version:      version,
		tail:         tail,
		shared:       shared,
		perRequest:   cfg.PerRequest,
		nonce:        nonce,
		allowedHosts: slices.Clone(cfg.AllowedHosts),
	}

	return e, nil
}

// webNonce returns the nonce web's router made for r, or "".
func webNonce(r *http.Request) string {
	return web.Nonce(r.Context())
}

// parseRoot executes cfg.Root once with markers for the assets and the page,
// and returns its pieces.
func parseRoot(cfg Config, assets []piece) ([]piece, error) {
	// Parse the root page.
	if cfg.Root == "" {
		return nil, errors.New("page: Root is empty")
	}

	tmpl, err := template.New("root").Parse(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("page: Root: %w", err)
	}

	// Execute it with markers html/template changes in any context but
	// HTML text, so a field in an attribute, a script or a comment is
	// caught by the count below.
	mark := rand.Text()
	assetsMark, pageMark := "<page-assets-"+mark+">", "<page-object-"+mark+">"

	var out strings.Builder
	data := struct{ Assets, Page template.HTML }{template.HTML(assetsMark), template.HTML(pageMark)}
	if err := tmpl.Execute(&out, data); err != nil {
		return nil, fmt.Errorf("page: Root: %w", err)
	}

	text := out.String()
	if strings.Count(text, assetsMark) != 1 || strings.Count(text, pageMark) != 1 {
		return nil, errors.New("page: Root must have {{.Assets}} and {{.Page}} once each, in HTML text")
	}

	// Build the page object's element.
	id := html.EscapeString(cmp.Or(cfg.RootID, "app"))
	pg := []piece{
		{text: []byte(`<script data-page="` + id + `" type="application/json"`)},
		{kind: pieceNonce},
		{text: []byte(">")},
		{kind: pieceJSON},
		{text: []byte(`</script><div id="` + id + `"></div>`)},
	}

	// Split the text around the markers, in the order they come.
	var pieces []piece
	for text != "" {
		ai, pi := strings.Index(text, assetsMark), strings.Index(text, pageMark)
		switch {
		case ai >= 0 && (pi < 0 || ai < pi):
			pieces = append(pieces, piece{text: []byte(text[:ai])})
			pieces = append(pieces, assets...)
			text = text[ai+len(assetsMark):]
		case pi >= 0:
			pieces = append(pieces, piece{text: []byte(text[:pi])})
			pieces = append(pieces, pg...)
			text = text[pi+len(pageMark):]
		default:
			pieces = append(pieces, piece{text: []byte(text)})
			text = ""
		}
	}

	return joinText(pieces), nil
}

// joinText merges neighbouring text pieces and drops empty ones.
func joinText(pieces []piece) []piece {
	var out []piece
	for _, p := range pieces {
		switch {
		case p.kind != pieceText:
			out = append(out, p)
		case len(p.text) == 0:
		case len(out) > 0 && out[len(out)-1].kind == pieceText:
			last := &out[len(out)-1]
			last.text = append(slices.Clip(last.text), p.text...)
		default:
			out = append(out, p)
		}
	}

	return out
}

// Render answers with the page component and its props, a Props or a struct:
// the HTML page on a first visit, the page object as JSON on an Inertia visit.
func (e *Engine) Render(w http.ResponseWriter, r *http.Request, component string, props any) error {
	return e.RenderStatus(w, r, http.StatusOK, component, props)
}

// RenderStatus is Render with status in place of 200, such as 403 for a page
// that says why a user may not go on. It refuses a status that cannot carry
// a page: 1xx, 3xx, 204, 205 and any outside 100 to 599.
func (e *Engine) RenderStatus(w http.ResponseWriter, r *http.Request, status int, component string, props any) error {
	op := probe.Start(r.Context(), probe.Page, component, "", nil)
	err := e.render(w, r, status, component, props)
	op.End(0, err)

	return err
}

// render is RenderStatus inside its span.
func (e *Engine) render(w http.ResponseWriter, r *http.Request, status int, component string, props any) error {
	// Refuse a call that cannot answer with a page.
	if component == "" {
		return errors.New("page: empty component")
	}

	if !carriesPage(status) {
		return fmt.Errorf("page: status %d cannot carry a page", status)
	}

	rb := getBuf()
	defer putBuf(rb)

	// Gather the page's props, then the per-request and the fixed shared ones.
	if err := collect(rb, props, rankPage); err != nil {
		return err
	}

	if e.perRequest != nil {
		shared, err := e.perRequest(r)
		if err != nil {
			return fmt.Errorf("page: PerRequest: %w", err)
		}

		for name, v := range shared {
			rb.entries = append(rb.entries, entry{name: name, val: v, rank: rankPerRequest})
		}
	}

	rb.entries = append(rb.entries, e.shared...)

	// Read the nonce before anything is written.
	inertia := r.Header.Get(headerInertia) != ""

	var nonce string
	if !inertia {
		nonce = e.nonce(r)
		if !validNonce(nonce) {
			return errors.New("page: Nonce returned a value that is not a CSP nonce")
		}
	}

	// Encode the page object.
	f := readFilter(r, component, inertia)
	if err := e.encode(r.Context(), rb, component, r.URL, f); err != nil {
		return err
	}

	// Answer with JSON or with the root page.
	h := w.Header()
	httphead.AddVary(h, headerInertia)

	if inertia {
		// Set the headers from one backing array, each value capped so
		// an append to one copies it.
		v := []string{"application/json", "nosniff", "no-store", "true"}
		h["Content-Type"] = v[0:1:1]
		h["X-Content-Type-Options"] = v[1:2:2]
		h["Cache-Control"] = v[2:3:3]
		h[headerInertia] = v[3:4:4]
		w.WriteHeader(status)
		rb.buf.WriteByte('\n')
		_, err := w.Write(rb.buf.Bytes())

		return err
	}

	h.Set("Content-Type", "text/html; charset=utf-8")
	rb.attr = append(rb.attr[:0], ` nonce="`...)
	rb.attr = append(rb.attr, nonce...)
	rb.attr = append(rb.attr, '"')
	w.WriteHeader(status)

	for _, p := range e.root {
		var b []byte
		switch p.kind {
		case pieceText:
			b = p.text
		case pieceJSON:
			b = rb.buf.Bytes()
		case pieceNonce:
			if nonce == "" {
				continue
			}

			b = rb.attr
		}

		if _, err := w.Write(b); err != nil {
			return err
		}
	}

	return nil
}

// carriesPage reports whether a response with status can be a page: a
// success other than 204 and 205, or an error.
func carriesPage(status int) bool {
	switch {
	case status == http.StatusNoContent, status == http.StatusResetContent:
		return false
	case status >= 200 && status < 300, status >= 400 && status < 600:
		return true
	default:
		return false
	}
}

// encode writes the page object to rb.buf.
func (e *Engine) encode(ctx context.Context, rb *renderBuf, component string, u *url.URL, f filter) error {
	// Sort by name, the page's own first among equal names.
	slices.SortFunc(rb.entries, func(a, b entry) int {
		return cmp.Or(strings.Compare(a.name, b.name), cmp.Compare(a.rank, b.rank))
	})

	// Open the object.
	buf := &rb.buf
	buf.WriteString(`{"component":`)
	writeString(buf, component)
	buf.WriteString(`,"props":{`)

	// Write each prop the request gets.
	first := true
	for i, en := range rb.entries {
		if i > 0 && en.name == rb.entries[i-1].name {
			continue
		}

		v, ok, err := resolve(ctx, en, f)
		if err != nil {
			return err
		}

		if !ok {
			continue
		}

		// Write the name.
		start := buf.Len()
		if !first {
			buf.WriteByte(',')
		}

		if en.key != nil {
			buf.Write(en.key)
		} else {
			writeString(buf, en.name)
			buf.WriteByte(':')
		}

		// Write the value.
		at := buf.Len()
		if en.raw != nil {
			buf.Write(en.raw)
		} else {
			if err := json.MarshalWrite(buf, v, jsonwire.Options); err != nil {
				return fmt.Errorf("page: prop %q: %w", en.name, err)
			}
		}

		// Cut the value to the dotted names the request gives under it.
		if f.dotted && !isAlways(en.val) {
			b, ok := f.narrow(en.name, buf.Bytes()[at:])
			if !ok {
				buf.Truncate(start)
				continue
			}

			buf.Truncate(at)
			buf.Write(b)
		}

		first = false
	}

	// Close it with the url and the version.
	buf.WriteString(`},"url":`)
	writeURL(buf, u)
	buf.Write(e.tail)

	return nil
}

// resolve returns the value of en for the request, and false when the
// request does not get it.
func resolve(ctx context.Context, en entry, f filter) (any, bool, error) {
	p, ok := en.val.(*prop)
	if !ok {
		return en.val, f.wants(en.name), nil
	}

	switch p.kind {
	case propAlways:
		return p.v, true, nil
	case propLazy:
		if !f.wants(en.name) {
			return nil, false, nil
		}
	case propOptional:
		if !f.partial || !f.wants(en.name) {
			return nil, false, nil
		}
	}

	if p.fn == nil {
		return nil, false, fmt.Errorf("page: prop %q has a nil func", en.name)
	}

	v, err := p.fn(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("page: prop %q: %w", en.name, err)
	}

	return v, true, nil
}

// filter is the partial reload a request asks for.
type filter struct {
	// partial is true for a partial reload of the rendered component.
	partial bool
	// only and except are the names in X-Inertia-Partial-Data and
	// X-Inertia-Partial-Except.
	only, except names
	// hasOnly is true when X-Inertia-Partial-Data is set.
	hasOnly bool
	// dotted is true when a partial header has a dotted name.
	dotted bool
}

// readFilter returns the partial reload r asks for of component.
func readFilter(r *http.Request, component string, inertia bool) filter {
	if !inertia || r.Header.Get(headerPartialComponent) != component {
		return filter{}
	}

	only, except := r.Header.Get(headerPartialData), r.Header.Get(headerPartialExcept)
	if only == "" && except == "" {
		return filter{}
	}

	return filter{
		partial: true,
		only:    parseNames(only),
		except:  parseNames(except),
		hasOnly: only != "",
		dotted:  strings.ContainsRune(only, '.') || strings.ContainsRune(except, '.'),
	}
}

// wants reports whether the request gets a plain, lazy or optional prop
// called name: one that only names, or a dotted name in it starts with, and
// that except does not name.
func (f *filter) wants(name string) bool {
	if !f.partial {
		return true
	}

	if f.except.has(name) {
		return false
	}

	return !f.hasOnly || f.only.has(name) || (f.dotted && len(f.only.under(name)) > 0)
}

// narrow cuts raw, the encoded value of the prop called name, to the dotted
// names under name: only keeps them, except then removes them. It returns
// false when only names nothing that raw holds.
func (f *filter) narrow(name string, raw []byte) ([]byte, bool) {
	// Keep what only names under name.
	if f.hasOnly && !f.only.has(name) {
		var ok bool
		if raw, ok = keepPaths(raw, f.only.under(name)); !ok {
			return nil, false
		}
	}

	// Remove what except names under name.
	if paths := f.except.under(name); len(paths) > 0 {
		return dropPaths(raw, paths)
	}

	return raw, true
}

// isAlways reports whether v is an Always prop.
func isAlways(v any) bool {
	p, ok := v.(*prop)

	return ok && p.kind == propAlways
}

// splitPaths groups dotted paths by their first key: whole holds the keys
// named alone, rest the remainders of the longer paths.
func splitPaths(paths []string) (whole map[string]bool, rest map[string][]string) {
	whole, rest = map[string]bool{}, map[string][]string{}
	for _, p := range paths {
		key, tail, dotted := strings.Cut(p, ".")
		if !dotted {
			whole[key] = true
			continue
		}

		rest[key] = append(rest[key], tail)
	}

	return whole, rest
}

// keepPaths returns the JSON object raw with only the keys paths name, and
// false when raw is not an object or holds none of them. The values come
// from a decode, so encoding them again does not fail.
func keepPaths(raw []byte, paths []string) ([]byte, bool) {
	// Read the object, or keep nothing.
	var obj map[string]jsontext.Value
	if jsonwire.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, false
	}

	// Keep each key named whole, then the named parts of the others.
	whole, rest := splitPaths(paths)
	out := make(map[string]jsontext.Value, len(paths))
	for key := range whole {
		if v, ok := obj[key]; ok {
			out[key] = v
		}
	}

	for key, tails := range rest {
		v, ok := obj[key]
		if !ok || whole[key] {
			continue
		}

		if b, ok := keepPaths(v, tails); ok {
			out[key] = b
		}
	}

	if len(out) == 0 {
		return nil, false
	}

	b, err := jsonwire.Marshal(out)

	return b, err == nil
}

// dropPaths returns the JSON object raw without the keys paths name. A
// value that is not an object is returned as it is. As in keepPaths, the
// encode does not fail.
func dropPaths(raw []byte, paths []string) ([]byte, bool) {
	// Read the object, or leave raw as it is.
	var obj map[string]jsontext.Value
	if jsonwire.Unmarshal(raw, &obj) != nil || obj == nil {
		return raw, true
	}

	// Remove each key named whole, then the named parts of the others.
	whole, rest := splitPaths(paths)
	for key := range whole {
		delete(obj, key)
	}

	for key, tails := range rest {
		v, ok := obj[key]
		if !ok || whole[key] {
			continue
		}

		if b, ok := dropPaths(v, tails); ok {
			obj[key] = b
		}
	}

	b, err := jsonwire.Marshal(obj)

	return b, err == nil
}

// names is the names read from a partial header, at most maxNames.
type names struct {
	n int
	v [maxNames]string
}

// parseNames reads the comma-separated names in s, up to the caps. A name
// of more than maxLevels dotted levels is ignored.
func parseNames(s string) names {
	// Cut s to maxNamesLen at a comma, so no name is cut short.
	if len(s) > maxNamesLen {
		s = s[:maxNamesLen+1]
		i := strings.LastIndexByte(s, ',')
		s = s[:max(i, 0)]
	}

	// Take each name, without spaces and empty ones.
	var ns names
	for s != "" && ns.n < maxNames {
		var name string
		name, s, _ = strings.Cut(s, ",")
		if name = strings.TrimSpace(name); name != "" && strings.Count(name, ".") < maxLevels {
			ns.v[ns.n] = name
			ns.n++
		}
	}

	return ns
}

// has reports whether name is one of ns.
func (ns *names) has(name string) bool {
	return slices.Contains(ns.v[:ns.n], name)
}

// under returns what follows name and a dot in each of ns that starts so.
func (ns *names) under(name string) []string {
	var out []string
	for _, n := range ns.v[:ns.n] {
		if tail, ok := strings.CutPrefix(n, name); ok && len(tail) > 1 && tail[0] == '.' {
			out = append(out, tail[1:])
		}
	}

	return out
}

// renderBuf is the reused state of one render.
type renderBuf struct {
	buf     bytes.Buffer
	entries []entry
	attr    []byte

	// props is struct props as encoding/json encodes them, and marks the
	// top-level Props it met.
	props bytes.Buffer
	marks []mark
	// opts encode struct props, rd and dec split them.
	opts json.Options
	rd   bytes.Reader
	dec  *jsontext.Decoder
}

// bufPool holds render buffers for reuse.
var bufPool = sync.Pool{New: func() any {
	rb := &renderBuf{}
	rb.opts = json.JoinOptions(jsonwire.Options, json.WithMarshalers(json.MarshalToFunc(rb.markProp)))
	rb.dec = jsontext.NewDecoder(&rb.rd)

	return rb
}}

// getBuf returns an empty render buffer.
func getBuf() *renderBuf {
	return bufPool.Get().(*renderBuf)
}

// putBuf empties rb and puts it back, unless it grew too big.
func putBuf(rb *renderBuf) {
	if rb.buf.Cap() > maxPooled || rb.props.Cap() > maxPooled || cap(rb.entries) > 1024 {
		return
	}

	rb.buf.Reset()
	rb.props.Reset()
	clear(rb.entries)
	rb.entries = rb.entries[:0]
	clear(rb.marks)
	rb.marks = rb.marks[:0]
	bufPool.Put(rb)
}

// writeString writes s to buf as a JSON string safe inside HTML.
func writeString(buf *bytes.Buffer, s string) {
	buf.Write(appendString(buf.AvailableBuffer(), s))
}

// writeURL writes the path and query of u to buf as a JSON string safe
// inside HTML, as u.RequestURI gives them but without its allocation.
func writeURL(buf *bytes.Buffer, u *url.URL) {
	b := append(buf.AvailableBuffer(), '"')
	b = appendEscaped(b, cmp.Or(u.EscapedPath(), "/"))
	if u.ForceQuery || u.RawQuery != "" {
		b = append(b, '?')
		b = appendEscaped(b, u.RawQuery)
	}

	buf.Write(append(b, '"'))
}

// hexDigits is the digits of a \u escape.
const hexDigits = "0123456789abcdef"

// appendString appends s as a JSON string that can sit in a <script>
// element: <, >, &, U+2028 and U+2029 are escaped as encoding/json does, and
// invalid UTF-8 becomes U+FFFD.
func appendString(b []byte, s string) []byte {
	b = append(b, '"')
	b = appendEscaped(b, s)

	return append(b, '"')
}

// appendEscaped appends s escaped for a JSON string, as appendString does,
// without the quotes.
func appendEscaped(b []byte, s string) []byte {
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&' {
				i++
				continue
			}

			b = append(b, s[start:i]...)
			switch c {
			case '"', '\\':
				b = append(b, '\\', c)
			case '\n':
				b = append(b, '\\', 'n')
			case '\r':
				b = append(b, '\\', 'r')
			case '\t':
				b = append(b, '\\', 't')
			case '\b':
				b = append(b, '\\', 'b')
			case '\f':
				b = append(b, '\\', 'f')
			default:
				b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			}

			i++
			start = i

			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			b = append(b, s[start:i]...)
			b = append(b, "\ufffd"...)
		case r == '\u2028' || r == '\u2029':
			b = append(b, s[start:i]...)
			b = append(b, '\\', 'u', '2', '0', '2', hexDigits[r&0xf])
		default:
			i += size
			continue
		}

		i += size
		start = i
	}

	return append(b, s[start:]...)
}

// validNonce reports whether s is empty or a CSP nonce: base64 or base64url
// characters with = padding at the end.
func validNonce(s string) bool {
	pad := false
	for _, c := range []byte(s) {
		switch {
		case c == '=':
			pad = true
		case pad:
			return false
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '+', c == '/', c == '-', c == '_':
		default:
			return false
		}
	}

	return true
}

// validHeader reports whether s has no control bytes, so it is safe in a
// header.
func validHeader(s string) bool {
	for _, c := range []byte(s) {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}

	return true
}
