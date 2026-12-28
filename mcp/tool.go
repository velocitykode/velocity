package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/auth"
	"go.vel.build/velocity/internal/aihook"
)

// Tool is an ai.Tool as the server shows it to clients.
type Tool struct {
	// Tool is the ai.Tool: Name, Description, Input, Run, Approval and
	// Timeout. Serial has no effect here.
	ai.Tool
	// Title is the name a client shows a person.
	Title string
	// Output is the result's schema; Func sets it from a struct Out.
	Output ai.Schema
	// ReadOnly says the tool changes nothing.
	ReadOnly bool
	// Additive says it changes things but deletes or overwrites nothing.
	Additive bool
	// Idempotent says a second call with the same input changes nothing
	// more.
	Idempotent bool
	// Closed says it touches only the app's own data, not the outside
	// world.
	Closed bool
	// Scopes must all be held by the credential, as auth.Need checks; nil
	// checks none.
	Scopes []string
	// Authorize returns nil when the request's user may make call, such as
	// when its target belongs to their organisation. It runs before the
	// Approval rule, so a refused call stores no approval, and again at
	// Decide. nil checks nothing here.
	Authorize func(ctx context.Context, call ai.ToolCall) error
}

// Func returns a tool whose arguments are In and whose result is Out, with
// Out's schema as Output when Out is a struct.
func Func[In, Out any](name, description string, fn func(ctx context.Context, in In) (Out, error)) Tool {
	t := Tool{Tool: ai.Func(name, description, fn)}
	if out := reflect.TypeFor[Out](); out.Kind() == reflect.Struct && out != reflect.TypeFor[Result]() {
		t.Output = ai.SchemaOf[Out]()
	}

	return t
}

// tool is a Tool as the server keeps it.
type tool struct {
	Tool
	// pos is its place in the list; wire is its tools/list entry.
	pos  uint64
	wire jsontext.Value
	// structured is true when Output is set: a value result goes as
	// structured content too.
	structured bool
}

// toolWire is a tool in tools/list.
type toolWire struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitzero"`
	Description string          `json:"description,omitzero"`
	Input       jsontext.Value  `json:"inputSchema"`
	Output      jsontext.Value  `json:"outputSchema,omitzero"`
	Annotations annotationsWire `json:"annotations"`
}

// annotationsWire are a tool's hints, all four always sent, so Go's zero
// value is the specification's default: destructive and open world.
type annotationsWire struct {
	ReadOnly    bool `json:"readOnlyHint"`
	Destructive bool `json:"destructiveHint"`
	Idempotent  bool `json:"idempotentHint"`
	OpenWorld   bool `json:"openWorldHint"`
}

// Tools adds tools, after those added before, and tells listening clients
// the list changed. It fails on a bad or taken name, a schema that did not
// build, or a tool with an Approval rule when the app has no database or
// the server no Live check. With such a tool the mcp_approvals table is
// checked when the app serves, or at once when it does already.
func (s *Server) Tools(ts ...Tool) error {
	// Have the approvals table checked for the first tool that needs it.
	if s.db != nil && slices.ContainsFunc(ts, func(t Tool) bool { return t.Approval != nil }) {
		if err := s.check(); err != nil {
			return err
		}
	}

	err := s.change(func(c *catalog) error {
		for _, t := range ts {
			// Check the tool.
			switch {
			case !validName(t.Name, 64, false):
				return fmt.Errorf("mcp: bad tool name %q: use 1 to 64 letters, digits, _ or -", t.Name)
			case c.tools[t.Name] != nil:
				return fmt.Errorf("mcp: tool %s is added twice", t.Name)
			case t.Run == nil:
				return fmt.Errorf("mcp: tool %s has no Run", t.Name)
			case t.Input.Err() != nil:
				return fmt.Errorf("mcp: tool %s: input: %w", t.Name, t.Input.Err())
			case t.Output.Err() != nil:
				return fmt.Errorf("mcp: tool %s: output: %w", t.Name, t.Output.Err())
			case t.Approval != nil && s.db == nil:
				return fmt.Errorf("mcp: tool %s waits for approval, which needs the app's database", t.Name)
			case t.Approval != nil && len(s.lives) == 0:
				return fmt.Errorf("mcp: tool %s waits for approval, which needs a Live check", t.Name)
			}

			if err := checkScopes("tool "+t.Name, t.Scopes); err != nil {
				return err
			}

			// Keep it with its list entry.
			tl := &tool{Tool: t, pos: s.pos(), structured: !reflect.ValueOf(t.Output).IsZero()}
			w := toolWire{Name: t.Name, Title: t.Title, Description: t.Description, Annotations: annotationsWire{
				ReadOnly: t.ReadOnly, Destructive: !t.ReadOnly && !t.Additive, Idempotent: t.Idempotent, OpenWorld: !t.Closed,
			}}
			w.Input, _ = t.Input.MarshalJSON()
			if tl.structured {
				w.Output, _ = t.Output.MarshalJSON()
			}

			tl.wire, _ = json.Marshal(w, json.Deterministic(true))
			tl.Scopes = cloneScopes(t.Scopes)
			c.toolList = append(c.toolList, tl)
			c.tools[t.Name] = tl
		}

		return nil
	})
	if err != nil {
		return err
	}

	s.deliver(Change{Kind: KindTool})

	return nil
}

// validName reports whether name is 1 to n ASCII letters, digits, _ or -,
// and . when dot is true.
func validName(name string, n int, dot bool) bool {
	if name == "" || len(name) > n {
		return false
	}

	for _, c := range []byte(name) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' && dot) {
			return false
		}
	}

	return true
}

// checkScopes refuses a scope that is not a scope token (RFC 6749, section
// 3.3), which auth.Need would panic on.
func checkScopes(what string, scopes []string) error {
	for _, sc := range scopes {
		if sc == "" || strings.ContainsFunc(sc, func(c rune) bool { return c < 0x21 || c > 0x7e || c == '"' || c == '\\' }) {
			return fmt.Errorf("mcp: %s: scope %q is not a scope token", what, sc)
		}
	}

	return nil
}

// cloneScopes returns a copy of scopes, keeping nil as nil, which checks
// none.
func cloneScopes(scopes []string) []string {
	if scopes == nil {
		return nil
	}

	return append([]string{}, scopes...)
}

// need runs auth.Need for scopes, unless there are none.
func need(ctx context.Context, scopes []string) error {
	if len(scopes) == 0 {
		return nil
	}

	return auth.Need(ctx, scopes...)
}

// holds reports whether the credential of ctx holds every one of scopes,
// as auth.Need would pass it, without Need's challenge: what a list or a
// listen checks. No scopes hold always.
func holds(ctx context.Context, scopes []string) bool {
	if len(scopes) == 0 {
		return true
	}

	if _, ok := auth.UserOf(ctx); !ok {
		return false
	}

	have, all := auth.Scopes((&http.Request{}).WithContext(ctx))
	for _, sc := range scopes {
		if !all && !slices.Contains(have, sc) {
			return false
		}
	}

	return true
}

// Result is a tool result with content other than JSON, such as an image
// or a link to a resource. A tool returns it in place of its value.
type Result struct {
	Content []Content
	// Structured is the value Output describes; nil for none.
	Structured any
}

// Content is one block of a result or a prompt message.
type Content struct {
	// Type is text, image, audio, resource_link or resource.
	Type string `json:"type"`
	Text string `json:"text,omitzero"`
	MIME string `json:"mimeType,omitzero"`
	// Data is base64 on the wire.
	Data     []byte    `json:"data,omitzero"`
	URI      string    `json:"uri,omitzero"`
	Name     string    `json:"name,omitzero"`
	Resource *Contents `json:"resource,omitzero"`
}

// MarshalJSON writes c with its text always for a text block, "" too, as
// the specification requires, and never for another type.
func (c Content) MarshalJSON() ([]byte, error) {
	type plain Content
	w := struct {
		plain
		Text *string `json:"text,omitzero"`
	}{plain: plain(c)}
	if c.Type == "text" || c.Text != "" {
		w.Text = &c.Text
	}

	return json.Marshal(w)
}

// Text returns a text block.
func Text(s string) Content { return Content{Type: "text", Text: s} }

// Image returns an image block of mime type.
func Image(mime string, b []byte) Content { return Content{Type: "image", MIME: mime, Data: b} }

// Link returns a link to the resource at uri.
func Link(uri, name string) Content { return Content{Type: "resource_link", URI: uri, Name: name} }

// toolResult is a tools/call result.
type toolResult struct {
	Content    []Content      `json:"content"`
	Structured jsontext.Value `json:"structuredContent,omitzero"`
	IsError    bool           `json:"isError,omitzero"`
}

// errorResult returns a tool error the client reads as text.
func errorResult(text string) jsontext.Value {
	b, _ := json.Marshal(toolResult{Content: []Content{Text(text)}, IsError: true})

	return b
}

// callKey is the context key of the call the tools/call gate found.
type callKey struct{}

// toolCall is a tools/call request after its gate.
type toolCall struct {
	tool *tool
	// args are the arguments as sent; callID the client's
	// build.vel/callId, "" for none.
	args   jsontext.Value
	callID string
}

// callParams are the params of tools/call.
type callParams struct {
	Name string         `json:"name"`
	Args jsontext.Value `json:"arguments"`
	Meta *struct {
		CallID string `json:"build.vel/callId"`
	} `json:"_meta"`
}

// unknownTool is the answer to a tool that is not there or Allow refuses,
// the same for both, so names cannot be probed.
func unknownTool(name string) *Error { return invalid("unknown tool: " + spanText(name)) }

// toolGate finds the tool, then checks Allow, the tool's scopes and the
// caller's rate.
func (s *Server) toolGate(ctx context.Context, params jsontext.Value) (context.Context, error) {
	// Read the call.
	var p callParams
	if params != nil {
		if err := json.Unmarshal(params, &p); err != nil {
			return ctx, invalid("invalid params")
		}
	}

	// Find the tool Allow passes; Allow runs first, so an unknown name and
	// a hidden one answer the same.
	allow, err := s.allowOf(ctx)
	if err != nil {
		return ctx, err
	}

	t := s.cat.Load().tools[p.Name]
	if t == nil || !allow(Feature{Kind: KindTool, Name: t.Name}) {
		return ctx, unknownTool(p.Name)
	}

	// The credential must hold the tool's scopes.
	if err := need(ctx, t.Scopes); err != nil {
		return ctx, err
	}

	// The caller must be under the rate.
	if s.rate != nil {
		sum := sha256.Sum256([]byte(ownerOf(ctx)))
		ok, wait, err := s.rate.Allow(ctx, hex.EncodeToString(sum[:16]))
		switch {
		case err != nil:
			return ctx, fmt.Errorf("mcp: rate limit: %w", err)
		case !ok:
			return ctx, &limited{wait: wait, err: fmt.Errorf("mcp: caller over %d tool calls a minute", s.cfg.Rate)}
		}
	}

	c := &toolCall{tool: t, args: p.Args}
	if p.Meta != nil {
		c.callID = p.Meta.CallID
	}

	return context.WithValue(ctx, callKey{}, c), nil
}

// callTool serves tools/call after its gate: check the input, fix the call
// ID, Authorize, then the Approval rule, which waits for a person, or the
// run.
func (s *Server) callTool(ctx context.Context, _ jsontext.Value) (any, error) {
	c := ctx.Value(callKey{}).(*toolCall)
	t := c.tool

	// Check the input as ai does; bad input is a tool error naming fields.
	args := c.args
	if args == nil {
		args = jsontext.Value("{}")
	}

	in, err := aihook.Check(&t.Tool.Tool, args)
	if err != nil {
		text, _ := aihook.Text(err)

		return errorResult(text), nil
	}

	// The call ID: from the client's call ID when it sent one, so a retry
	// gets the same one, else fresh. The approval's call key is the same
	// hash, with no call ID when none came; it names the credential too, so
	// another credential of the user never shares an approval.
	user, _ := auth.UserOf(ctx)
	key := hashID(s.name, user, callerOf(ctx), t.Name, digestArgs(in), c.callID)
	call := ai.ToolCall{ID: key, Name: t.Name, Input: in}
	if c.callID == "" {
		call.ID = rand.Text()
	}

	// The user must be allowed to make this call before anything else.
	if t.Authorize != nil {
		if err := t.Authorize(ctx, call); err != nil {
			return s.toolFailed(ctx, t, err)
		}
	}

	// A call the Approval rule picks waits for a person.
	if t.Approval != nil {
		wait, err := t.Approval(ctx, call)
		if err != nil {
			return s.toolFailed(ctx, t, err)
		}

		if wait {
			return s.gated(ctx, t, call, key, user, c.callID != "")
		}
	}

	return s.run(ctx, t, call)
}

// run runs call of t as ai does and returns its result.
func (s *Server) run(ctx context.Context, t *tool, call ai.ToolCall) (any, error) {
	out, _, err := aihook.Run(ctx, &t.Tool.Tool, call)
	if err != nil {
		return s.toolFailed(ctx, t, err)
	}

	return s.render(ctx, t, out), nil
}

// toolFailed returns err as the tool error the client reads, logging what
// it may not read; a question for the user goes to the dispatcher.
func (s *Server) toolFailed(ctx context.Context, t *tool, err error) (any, error) {
	if _, ok := errors.AsType[*inputNeeded](err); ok {
		return nil, err
	}

	return s.errText(ctx, t, err), nil
}

// errText returns err as the tool error the client reads: a problem's own
// text, else "tool failed" and a log line.
func (s *Server) errText(ctx context.Context, t *tool, err error) jsontext.Value {
	text, ok := aihook.Text(err)
	if !ok {
		s.log.Error(ctx, "mcp: tool failed", "tool", t.Name, "error", err)
	}

	return errorResult(text)
}

// render returns out, a tool's value, as its result: a Result as it is,
// any other value as JSON text, and as structured content when the tool
// has Output. A result over MaxResult is a tool error.
func (s *Server) render(ctx context.Context, t *tool, out any) jsontext.Value {
	// Shape the result.
	var r toolResult
	var structured any
	switch v := out.(type) {
	case Result:
		r.Content, structured = v.Content, v.Structured
	case *Result:
		if v != nil {
			r.Content, structured = v.Content, v.Structured
		}
	default:
		b, err := json.Marshal(out, json.Deterministic(true))
		if err != nil {
			s.log.Error(ctx, "mcp: tool result does not encode", "tool", t.Name, "error", err)

			return errorResult("tool failed")
		}

		r.Content = []Content{Text(string(b))}
		if t.structured {
			structured = jsontext.Value(b)
		}
	}

	// Structured content is an object, or nothing: null sends none, any
	// other value is the tool's mistake, a tool error and a log line.
	if structured != nil {
		b, err := json.Marshal(structured, json.Deterministic(true))
		switch v := jsontext.Value(b); {
		case err != nil:
			s.log.Error(ctx, "mcp: tool result does not encode", "tool", t.Name, "error", err)

			return errorResult("tool failed")
		case v.Kind() == '{':
			r.Structured = v
		case v.Kind() != 'n':
			s.log.Error(ctx, "mcp: tool structured result is not an object", "tool", t.Name, "kind", v.Kind().String())

			return errorResult("tool failed")
		}
	}

	if r.Content == nil {
		r.Content = []Content{}
	}

	// Encode it within MaxResult; its parts are plain values and JSON
	// that encoded already, so this cannot fail.
	b, _ := json.Marshal(r, json.Deterministic(true))
	if len(b) > s.cfg.MaxResult {
		return errorResult(fmt.Sprintf("result is %d bytes; at most %d", len(b), s.cfg.MaxResult))
	}

	return b
}

// idEncoding writes call IDs: base32 without padding.
var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// hashID returns 26 base32 characters of the SHA-256 of parts, each after
// its length, so no two lists of parts share a hash input.
func hashID(parts ...string) string {
	h := sha256.New()
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write([]byte(p))
	}

	return idEncoding.EncodeToString(h.Sum(nil))[:26]
}

// digestArgs returns the SHA-256 of in, checked arguments, in RFC 8785
// form with integers kept exact, as text.
func digestArgs(in jsontext.Value) string {
	c := in.Clone()
	_ = c.Canonicalize(jsontext.CanonicalizeRawInts(false))
	sum := sha256.Sum256(c)

	return string(sum[:])
}
