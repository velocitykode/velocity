// Package openai registers the openai driver of package ai, which speaks
// the OpenAI Chat Completions API: AIDriver=openai. AIURL replaces its base
// URL, https://api.openai.com/v1, for any endpoint that speaks the same
// API, such as Ollama's http://localhost:11434/v1. It makes embeddings.
//
//	import _ "go.vel.build/velocity/ai/openai"
package openai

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
	"maps"
	"net/http"
	"slices"
	"strings"

	velocity "go.vel.build/velocity"
	"go.vel.build/velocity/ai"
	"go.vel.build/velocity/db"
	"go.vel.build/velocity/httpclient"
	"go.vel.build/velocity/internal/aihook"
	"go.vel.build/velocity/internal/aiwire"
	"go.vel.build/velocity/internal/hostclient"
)

func init() { ai.Register(driver{}) }

// maxEvent bounds one stream event: a compatible server may send a whole
// tool call in one chunk, so it is the HTTP client's default body cap.
const maxEvent = 1 << 20

// dialect is what OpenAI's structured outputs enforce
// (https://developers.openai.com/api/docs/guides/structured-outputs).
var dialect = ai.Dialect{Bounds: true, Lengths: true, Items: true, Pattern: true, Formats: []string{"date-time", "time", "date", "duration", "email", "hostname", "ipv4", "ipv6", "uuid"}}

// driver opens the provider.
type driver struct{}

// Name returns openai.
func (driver) Name() string { return "openai" }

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

	if err != nil {
		return nil, err
	}

	base := strings.TrimSuffix(cmp.Or(cfg.URL, "https://api.openai.com/v1"), "/")

	return &provider{client: c, done: done, gate: aiwire.NewGate(cfg.MaxInFlight), base: base, cfg: cfg}, nil
}

// provider sends Chat Completions calls.
type provider struct {
	client *httpclient.Client
	done   func() error
	gate   aiwire.Gate
	base   string
	cfg    ai.Config
}

// Close releases a private AIURL's client.
func (p *provider) Close() error { return p.done() }

// call returns a call to path with body and key.
func (p *provider) call(path string, body any, key string) aiwire.Call {
	return aiwire.Call{
		Client: p.client, Gate: p.gate, Provider: "openai", URL: p.base + path, Body: body,
		Header: http.Header{"Authorization": {"Bearer " + key}}, Idle: p.cfg.Idle,
	}
}

// Send sends one Chat Completions call and yields its reply as it streams.
func (p *provider) Send(ctx context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		// Build the body.
		body, err := request(req)
		if err != nil {
			yield(ai.Chunk{}, err)
			return
		}

		// Send it, and read its chunks until [DONE].
		c := p.call("/chat/completions", body, req.Key.Reveal())
		c.MaxEvent, c.MaxStream, c.Progress = maxEvent, int64(req.MaxTokens)*512+1<<20, progress
		r := &reader{max: req.MaxTokens * 32, maxCalls: 2 * p.cfg.MaxToolCalls, calls: map[int]*fragment{}, header: c.Header}
		for e, err := range aiwire.Events(ctx, c) {
			if err != nil {
				yield(ai.Chunk{}, refine(err))
				return
			}

			chunks, done, err := r.read(e)
			if err != nil {
				yield(ai.Chunk{}, err)
				return
			}

			for _, ch := range chunks {
				if !yield(ch, nil) {
					return
				}
			}

			if done {
				return
			}
		}

		// A stream that ends before [DONE] was cut.
		yield(ai.Chunk{}, io.ErrUnexpectedEOF)
	}
}

// body is a Chat Completions request.
type body struct {
	Model         string    `json:"model"`
	Messages      []message `json:"messages"`
	Tools         []tool    `json:"tools,omitzero"`
	MaxTokens     int       `json:"max_completion_tokens"`
	Stream        bool      `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	ResponseFormat *format `json:"response_format,omitzero"`
}

// format asks for a reply that fits a JSON schema.
type format struct {
	Type       string `json:"type"`
	JSONSchema struct {
		Name   string         `json:"name"`
		Schema jsontext.Value `json:"schema"`
		Strict bool           `json:"strict"`
	} `json:"json_schema"`
}

// tool is a function tool.
type tool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitzero"`
		Parameters  jsontext.Value `json:"parameters"`
	} `json:"function"`
}

// message is one message of a request; Content is a string or parts.
type message struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitzero"`
	ToolCallID string     `json:"tool_call_id,omitzero"`
}

// toolCall is an assistant's call.
type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// part is one part of a user message's content.
type part struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitzero"`
	ImageURL *imageURL `json:"image_url,omitzero"`
	File     *file     `json:"file,omitzero"`
}

type imageURL struct {
	URL string `json:"url"`
}

type file struct {
	Filename string `json:"filename"`
	FileData string `json:"file_data"`
}

// errFile is the error of a file that is neither an image nor a PDF.
var errFile = errors.New("openai: a file must be an image or a PDF")

// mediaType reports whether s is a type/subtype of token characters alone,
// with no parameters.
func mediaType(s string) bool {
	typ, sub, ok := strings.Cut(s, "/")

	return ok && token(typ) && token(sub)
}

// token reports whether s is one or more of HTTP's token characters.
func token(s string) bool {
	return s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!#$%&'*+-.^_`|~") == ""
}

// request returns req as a Chat Completions body: instructions as the
// system message, a tool call and its result matched by the provider's ID,
// never as plain text.
func request(req ai.Request) (*body, error) {
	b := &body{Model: req.Model, MaxTokens: req.MaxTokens, Stream: true}
	b.StreamOptions.IncludeUsage = true
	for _, t := range req.Tools {
		var tl tool
		tl.Type = "function"
		tl.Function.Name, tl.Function.Description, tl.Function.Parameters = t.Name, t.Description, t.Input.JSON(dialect)
		b.Tools = append(b.Tools, tl)
	}

	if req.Output != nil {
		b.ResponseFormat = &format{Type: "json_schema"}
		b.ResponseFormat.JSONSchema.Name, b.ResponseFormat.JSONSchema.Schema, b.ResponseFormat.JSONSchema.Strict = "answer", req.Output.JSON(dialect), true
	}

	if req.Instructions != "" {
		b.Messages = append(b.Messages, message{Role: "system", Content: req.Instructions})
	}

	// Write each message; a tool message is one message per result.
	wires := map[string]string{}
	for _, m := range req.Messages {
		ms, err := messagesOf(m, wires)
		if err != nil {
			return nil, err
		}

		b.Messages = append(b.Messages, ms...)
	}

	return b, nil
}

// messagesOf returns m as messages. wires maps each call's ID to the ID the
// provider gave it.
func messagesOf(m ai.Message, wires map[string]string) ([]message, error) {
	switch m.Role {
	case ai.RoleTool:
		var ms []message
		for _, r := range m.Results {
			ms = append(ms, message{Role: "tool", ToolCallID: cmp.Or(wires[r.Call], r.Call), Content: r.Content})
		}

		return ms, nil
	case ai.RoleAssistant:
		am := message{Role: "assistant"}
		if m.Text != "" {
			am.Content = m.Text
		}

		for _, c := range m.Calls {
			wires[c.ID] = cmp.Or(c.Wire, c.ID)
			var tc toolCall
			tc.ID, tc.Type = wires[c.ID], "function"
			tc.Function.Name, tc.Function.Arguments = c.Name, string(c.Input)
			am.ToolCalls = append(am.ToolCalls, tc)
		}

		return []message{am}, nil
	}

	// A user message is its text, or parts when it has files.
	if len(m.Files) == 0 {
		return []message{{Role: "user", Content: m.Text}}, nil
	}

	parts := []part{{Type: "text", Text: m.Text}}
	for i, f := range m.Files {
		// The type goes into a data URL, so it must be type/subtype alone.
		if !mediaType(f.Type) {
			return nil, errFile
		}

		url := "data:" + f.Type + ";base64," + base64.StdEncoding.EncodeToString(f.Data)
		switch {
		case strings.HasPrefix(f.Type, "image/"):
			parts = append(parts, part{Type: "image_url", ImageURL: &imageURL{URL: url}})
		case f.Type == "application/pdf":
			parts = append(parts, part{Type: "file", File: &file{Filename: fmt.Sprintf("file%d.pdf", i+1), FileData: url}})
		default:
			return nil, errFile
		}
	}

	return []message{{Role: "user", Content: parts}}, nil
}

// chunk is the part of a stream chunk the reader uses.
type chunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
		Details    struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Type string `json:"type"`
		Code string `json:"code"`
	} `json:"error"`
}

// done is the data of the stream's last event.
const done = "[DONE]"

// progress reports whether e moves the reply on: text, a call's part, a
// finish reason or usage. An empty chunk does not.
func progress(e httpclient.Event) bool {
	if e.Data == done {
		return true
	}

	var c chunk
	if json.Unmarshal([]byte(e.Data), &c) != nil {
		return true
	}

	for _, ch := range c.Choices {
		if ch.Delta.Content != "" || len(ch.Delta.ToolCalls) > 0 || ch.FinishReason != "" {
			return true
		}
	}

	return c.Usage != nil
}

// fragment is a tool call being read.
type fragment struct {
	id, name string
	args     strings.Builder
}

// reader turns stream chunks into ai chunks.
type reader struct {
	// max bounds the text and arguments held; held counts them. maxCalls
	// bounds the tool calls one reply opens.
	max, held, maxCalls int
	calls               map[int]*fragment
	header              http.Header
	usage               ai.Usage
	stop                string
	id, model           string
}

// read reads one event; done is true at [DONE].
func (r *reader) read(e httpclient.Event) (out []ai.Chunk, end bool, err error) {
	// The last event sends the calls, then the end.
	if e.Data == done {
		for _, i := range slices.Sorted(maps.Keys(r.calls)) {
			f := r.calls[i]
			out = append(out, ai.Chunk{Call: &ai.ToolCall{Name: f.name, Wire: f.id, Input: jsontext.Value(cmp.Or(f.args.String(), "{}"))}})
		}

		return append(out, ai.Chunk{Stop: stopOf(r.stop), Usage: r.usage, Model: r.model, ID: r.id}), true, nil
	}

	var c chunk
	if err := json.Unmarshal([]byte(e.Data), &c); err != nil {
		return nil, false, fmt.Errorf("openai: chunk: %w", ai.ErrReply)
	}

	if c.Error != nil {
		return nil, false, aihook.ProviderError("openai", kindOf(c.Error.Code, c.Error.Type, "failed"), 0, 0, aiwire.Redact([]byte(e.Data), r.header))
	}

	r.id, r.model = cmp.Or(c.ID, r.id), cmp.Or(c.Model, r.model)
	if u := c.Usage; u != nil {
		r.usage = ai.Usage{Input: u.Prompt, Output: u.Completion, CacheRead: u.Details.Cached}
	}

	// Gather text and the parts of each call.
	for _, ch := range c.Choices {
		r.stop = cmp.Or(ch.FinishReason, r.stop)
		if err := r.hold(len(ch.Delta.Content)); err != nil {
			return nil, false, err
		}

		if ch.Delta.Content != "" {
			out = append(out, ai.Chunk{Text: ch.Delta.Content})
		}

		for _, tc := range ch.Delta.ToolCalls {
			// A new call past twice MaxToolCalls makes the reply malformed:
			// stop before holding more.
			f := r.calls[tc.Index]
			if f == nil {
				if len(r.calls) == r.maxCalls {
					return nil, false, fmt.Errorf("openai: %w: more than %d tool calls in one reply", ai.ErrReply, r.maxCalls)
				}

				f = &fragment{}
				r.calls[tc.Index] = f
			}

			f.id, f.name = cmp.Or(f.id, tc.ID), cmp.Or(f.name, tc.Function.Name)
			f.args.WriteString(tc.Function.Arguments)
			if err := r.hold(len(tc.Function.Arguments)); err != nil {
				return nil, false, err
			}
		}
	}

	return out, false, nil
}

// hold counts n more bytes of text or arguments against the reply's bound.
func (r *reader) hold(n int) error {
	if r.held += n; r.held > r.max {
		return fmt.Errorf("%w: a reply over %d bytes", httpclient.ErrTooLarge, r.max)
	}

	return nil
}

// stopOf maps a finish_reason.
func stopOf(s string) ai.Stop {
	switch s {
	case "stop":
		return ai.StopDone
	case "length":
		return ai.StopLength
	case "tool_calls", "function_call":
		return ai.StopTool
	case "content_filter":
		return ai.StopRefused
	}

	return ai.StopOther
}

// kindOf maps an error's code and type
// (https://developers.openai.com/api/docs/guides/error-codes) to its kind,
// or or for ones it does not know.
func kindOf(code, typ, or string) string {
	switch {
	case code == "insufficient_quota", typ == "insufficient_quota", code == "credit_balance_exhausted", strings.HasSuffix(code, "_limit_exceeded"):
		return "credits"
	case code == "server_is_overloaded":
		return "overloaded"
	case typ == "rate_limit_error", code == "slow_down", code == "rate_limit_exceeded":
		return "rate_limited"
	}

	return or
}

// refine names an answer's kind from its body's error code and type.
func refine(err error) error {
	pe, ok := errors.AsType[*ai.ProviderError](err)
	if !ok {
		return err
	}

	var b struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(pe.Body(), &b) != nil {
		return err
	}

	return aihook.ProviderError(pe.Provider, kindOf(b.Error.Code, b.Error.Type, pe.Kind), pe.Status, pe.RetryAfter, pe.Body())
}

// EmbedLimits returns 2048 inputs, OpenAI's most per request, and 1 MiB,
// under its 300,000 tokens per request at its estimate of about 4
// characters a token
// (https://developers.openai.com/api/reference/resources/embeddings/methods/create).
func (p *provider) EmbedLimits() (inputs, bytes int) { return 2048, 1 << 20 }

// embedBody is an embeddings request.
type embedBody struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	Dimensions     int      `json:"dimensions,omitzero"`
	EncodingFormat string   `json:"encoding_format"`
}

// embedReply is an embeddings answer.
type embedReply struct {
	Data []struct {
		Embedding db.Vector `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
	Usage struct {
		Prompt int `json:"prompt_tokens"`
	} `json:"usage"`
}

// Embed makes one embeddings request. OpenAI takes no purpose.
func (p *provider) Embed(ctx context.Context, req ai.EmbedRequest) ([]db.Vector, ai.Usage, error) {
	// Send it; it does not stream.
	c := p.call("/embeddings", embedBody{Model: req.Model, Input: req.Inputs, Dimensions: req.Dims, EncodingFormat: "float"}, req.Key.Reveal())
	c.MaxStream = 64 << 20
	r, err := aiwire.JSON[embedReply](ctx, c)
	if err != nil {
		return nil, ai.Usage{}, refine(err)
	}

	// Put each vector at its input's place.
	out := make([]db.Vector, len(req.Inputs))
	for _, d := range r.Data {
		if d.Index < 0 || d.Index >= len(out) {
			return nil, ai.Usage{}, fmt.Errorf("openai: embedding index %d of %d inputs: %w", d.Index, len(out), ai.ErrEmbed)
		}

		out[d.Index] = d.Embedding
	}

	return out, ai.Usage{Input: r.Usage.Prompt}, nil
}
