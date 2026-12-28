// Package anthropic registers the anthropic driver of package ai, which
// speaks the Anthropic Messages API: AIDriver=anthropic. AIURL replaces its
// base URL, https://api.anthropic.com. It makes no embeddings.
//
//	import _ "go.vel.build/velocity/ai/anthropic"
package anthropic

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/aiwire"
	"go.vel.build/velocity/internal/hostclient"
)

func init() { ai.Register(driver{}) }

// version is the anthropic-version header the docs' examples send
// (https://platform.claude.com/docs/en/build-with-claude/streaming).
const version = "2026-10-21"

// maxEvent bounds one stream event: Anthropic sends deltas, and a
// message_start with no content. An estimate, not measured.
const maxEvent = 256 << 10

// dialect is what Anthropic's structured outputs enforce
// (https://platform.claude.com/docs/en/build-with-claude/structured-outputs/schema-rules).
var dialect = ai.Dialect{Pattern: true, Formats: []string{"date-time", "time", "date", "duration", "email", "hostname", "uri", "ipv4", "ipv6", "uuid"}}

// driver opens the provider.
type driver struct{}

// Name returns anthropic.
func (driver) Name() string { return "anthropic" }

// Open returns the provider for cfg, on the app's HTTP client, or a client
// of its own for a private AIURL.
func (driver) Open(ctx context.Context, app *velocity.App, cfg ai.Config) (ai.Provider, error) {
	// Refuse a URL the key would cross in clear, then get its client.
	var c *httpclient.Client
	var done func() error
	err := aiwire.CheckURL(cfg.URL)
	if err == nil {
		c, done, err = hostclient.New(ctx, app, cfg.URL)
	}

	base := strings.TrimSuffix(cmp.Or(cfg.URL, "https://api.anthropic.com"), "/")
	if err != nil {
		return nil, err
	}

	return &provider{client: c, done: done, gate: aiwire.NewGate(cfg.MaxInFlight), url: base + "/v1/messages", cfg: cfg}, nil
}

// provider sends Messages calls.
type provider struct {
	client *httpclient.Client
	done   func() error
	gate   aiwire.Gate
	url    string
	cfg    ai.Config
}

// Close releases a private AIURL's client.
func (p *provider) Close() error { return p.done() }

// Send sends one Messages call and yields its reply as it streams.
func (p *provider) Send(ctx context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		// Build the body.
		body, err := request(req)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}

		// Send it, and read its events.
		c := aiwire.Call{
			Client: p.client, Gate: p.gate, Provider: "anthropic", URL: p.url, Body: body,
			Header: http.Header{"X-Api-Key": {req.Key.Reveal()}, "Anthropic-Version": {version}},
			Idle:   p.cfg.Idle, MaxEvent: maxEvent, MaxStream: int64(req.MaxTokens)*512 + 1<<20,
			Progress: func(e httpclient.Event) bool { return e.Name != "ping" },
		}
		r := &reader{max: req.MaxTokens * 32, maxCalls: 2 * p.cfg.MaxToolCalls, blocks: map[int]*block{}, header: c.Header}
		for e, err := range aiwire.Events(ctx, c) {
			if err != nil {
				yield(ai.Chunk{}, refine(err))
				return
			}

			ch, done, err := r.read(e)
			if err != nil {
				yield(ai.Chunk{}, err)
				return
			}

			if (ch != ai.Chunk{} || done) && !yield(ch, nil) {
				return
			}

			if done {
				return
			}
		}

		// A stream that ends before message_stop was cut.
		yield(ai.Chunk{}, io.ErrUnexpectedEOF)
	}
}

// body is a Messages request.
type body struct {
	Model     string       `json:"model"`
	MaxTokens int          `json:"max_tokens"`
	System    string       `json:"system,omitzero"`
	Messages  []message    `json:"messages"`
	Tools     []tool       `json:"tools,omitzero"`
	Stream    bool         `json:"stream"`
	Output    *outputFrame `json:"output_config,omitzero"`
}

// outputFrame asks for a reply that fits a JSON schema.
type outputFrame struct {
	Format struct {
		Type   string         `json:"type"`
		Schema jsontext.Value `json:"schema"`
	} `json:"format"`
}

// tool is a tool as Anthropic is told it.
type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	InputSchema jsontext.Value `json:"input_schema"`
}

// message is one message of a request.
type message struct {
	Role    string    `json:"role"`
	Content []content `json:"content"`
}

// content is one block of a message.
type content struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitzero"`
	Source    *source        `json:"source,omitzero"`
	ID        string         `json:"id,omitzero"`
	Name      string         `json:"name,omitzero"`
	Input     jsontext.Value `json:"input,omitzero"`
	ToolUseID string         `json:"tool_use_id,omitzero"`
	Content   string         `json:"content,omitzero"`
	IsError   bool           `json:"is_error,omitzero"`
}

// source is a file's bytes, base64.
type source struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// images are the image types Anthropic takes
// (https://platform.claude.com/docs/en/build-with-claude/vision).
var images = map[string]bool{"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true}

// errFile is the error of a file type Anthropic does not take.
var errFile = errors.New("anthropic: a file must be a JPEG, PNG, GIF or WebP image, or a PDF")

// request returns req as a Messages body: instructions in system, a tool
// call and its result as blocks matched by the provider's ID, never as
// plain text.
func request(req ai.Request) (*body, error) {
	b := &body{Model: req.Model, MaxTokens: req.MaxTokens, System: req.Instructions, Stream: true}
	for _, t := range req.Tools {
		b.Tools = append(b.Tools, tool{Name: t.Name, Description: t.Description, InputSchema: t.Input.JSON(dialect)})
	}

	if req.Output != nil {
		b.Output = &outputFrame{}
		b.Output.Format.Type, b.Output.Format.Schema = "json_schema", req.Output.JSON(dialect)
	}

	// Write each message as blocks, joining a run of one role into one
	// message, as the roles must take turns.
	wires := map[string]string{}
	for _, m := range req.Messages {
		role, blocks, err := blocksOf(m, wires)
		if err != nil {
			return nil, err
		}

		if n := len(b.Messages); n > 0 && b.Messages[n-1].Role == role {
			b.Messages[n-1].Content = append(b.Messages[n-1].Content, blocks...)
			continue
		}

		b.Messages = append(b.Messages, message{Role: role, Content: blocks})
	}

	return b, nil
}

// blocksOf returns m's role and blocks. wires maps each call's ID to the
// ID the provider gave it, so a result answers the call as the provider
// named it.
func blocksOf(m ai.Message, wires map[string]string) (string, []content, error) {
	var blocks []content
	switch m.Role {
	case ai.RoleTool:
		for _, r := range m.Results {
			blocks = append(blocks, content{Type: "tool_result", ToolUseID: cmp.Or(wires[r.Call], r.Call), Content: r.Content, IsError: r.Error})
		}

		return "user", blocks, nil
	case ai.RoleAssistant:
		if m.Text != "" {
			blocks = append(blocks, content{Type: "text", Text: m.Text})
		}

		for _, c := range m.Calls {
			wires[c.ID] = cmp.Or(c.Wire, c.ID)
			blocks = append(blocks, content{Type: "tool_use", ID: wires[c.ID], Name: c.Name, Input: c.Input})
		}

		return "assistant", blocks, nil
	}

	// A user message: its files, then its text.
	for _, f := range m.Files {
		kind := "image"
		switch {
		case f.Type == "application/pdf":
			kind = "document"
		case !images[f.Type]:
			return "", nil, errFile
		}

		blocks = append(blocks, content{Type: kind, Source: &source{Type: "base64", MediaType: f.Type, Data: base64.StdEncoding.EncodeToString(f.Data)}})
	}

	return "user", append(blocks, content{Type: "text", Text: m.Text}), nil
}

// event is the part of a stream event the reader uses.
type event struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage usage  `json:"usage"`
	} `json:"message"`
	ContentBlock struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage usage `json:"usage"`
	Error struct {
		Type string `json:"type"`
	} `json:"error"`
}

// usage is Anthropic's token counts.
type usage struct {
	Input      int `json:"input_tokens"`
	Output     int `json:"output_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
}

// block is a tool_use block being read.
type block struct {
	id, name string
	input    strings.Builder
}

// reader turns stream events into chunks.
type reader struct {
	// max bounds the text and arguments held; held counts them.
	max, held int
	// maxCalls bounds the tool calls one reply opens; calls counts them.
	maxCalls, calls int
	blocks          map[int]*block
	header          http.Header
	usage           usage
	stop            string
	id, model       string
}

// read reads one event; done is true at message_stop.
func (r *reader) read(e httpclient.Event) (ch ai.Chunk, done bool, err error) {
	var ev event
	if err := json.Unmarshal([]byte(e.Data), &ev); err != nil {
		return ch, false, fmt.Errorf("anthropic: %s event: %w", e.Name, ai.ErrReply)
	}

	switch ev.Type {
	case "message_start":
		r.id, r.model, r.usage = ev.Message.ID, ev.Message.Model, ev.Message.Usage
	case "content_block_start":
		if ev.ContentBlock.Type == "tool_use" {
			// Past twice MaxToolCalls the reply is malformed: stop before
			// holding more.
			if r.calls++; r.calls > r.maxCalls {
				return ch, false, fmt.Errorf("anthropic: %w: more than %d tool calls in one reply", ai.ErrReply, r.maxCalls)
			}

			r.blocks[ev.Index] = &block{id: ev.ContentBlock.ID, name: ev.ContentBlock.Name}
		}
	case "content_block_delta":
		err = r.hold(len(ev.Delta.Text) + len(ev.Delta.PartialJSON))
		ch.Text = ev.Delta.Text
		if b := r.blocks[ev.Index]; b != nil {
			b.input.WriteString(ev.Delta.PartialJSON)
		}
	case "content_block_stop":
		if b := r.blocks[ev.Index]; b != nil {
			ch.Call = &ai.ToolCall{Name: b.name, Wire: b.id, Input: jsontext.Value(cmp.Or(b.input.String(), "{}"))}
			delete(r.blocks, ev.Index)
		}
	case "message_delta":
		// Its usage counts are the whole message's so far.
		r.stop = cmp.Or(ev.Delta.StopReason, r.stop)
		r.usage.Output = max(r.usage.Output, ev.Usage.Output)
		r.usage.Input = max(r.usage.Input, ev.Usage.Input)
		r.usage.CacheWrite = max(r.usage.CacheWrite, ev.Usage.CacheWrite)
		r.usage.CacheRead = max(r.usage.CacheRead, ev.Usage.CacheRead)
	case "message_stop":
		u := r.usage
		ch = ai.Chunk{Stop: stopOf(r.stop), Model: r.model, ID: r.id, Usage: ai.Usage{Input: u.Input + u.CacheWrite + u.CacheRead, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}}

		return ch, true, nil
	case "error":
		return ch, false, aihook.ProviderError("anthropic", kindOf(ev.Error.Type, "failed"), 0, 0, aiwire.Redact([]byte(e.Data), r.header))
	}

	return ch, false, err
}

// hold counts n more bytes of text or arguments against the reply's bound.
func (r *reader) hold(n int) error {
	if r.held += n; r.held > r.max {
		return fmt.Errorf("%w: a reply over %d bytes", httpclient.ErrTooLarge, r.max)
	}

	return nil
}

// stopOf maps a stop_reason
// (https://platform.claude.com/docs/en/build-with-claude/handling-stop-reasons).
func stopOf(s string) ai.Stop {
	switch s {
	case "end_turn", "stop_sequence":
		return ai.StopDone
	case "max_tokens", "model_context_window_exceeded":
		return ai.StopLength
	case "tool_use":
		return ai.StopTool
	case "refusal":
		return ai.StopRefused
	}

	return ai.StopOther
}

// kindOf maps an error type (https://platform.claude.com/docs/en/api/errors)
// to its kind, or or for a type it does not know.
func kindOf(typ, or string) string {
	switch typ {
	case "rate_limit_error":
		return "rate_limited"
	case "overloaded_error":
		return "overloaded"
	case "billing_error":
		return "credits"
	case "authentication_error", "permission_error":
		return "auth"
	case "invalid_request_error", "not_found_error", "request_too_large":
		return "invalid"
	case "api_error", "timeout_error":
		return "failed"
	}

	return or
}

// refine names an answer's kind from its body's error type.
func refine(err error) error {
	pe, ok := errors.AsType[*ai.ProviderError](err)
	if !ok {
		return err
	}

	var b struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(pe.Body(), &b) != nil {
		return err
	}

	return aihook.ProviderError(pe.Provider, kindOf(b.Error.Type, pe.Kind), pe.Status, pe.RetryAfter, pe.Body())
}
