package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.vel.build/velocity/ai"
)

// Input is one thing a server asks a person for during a call. Message and
// the form are the server's text: show them as text, with Server beside.
type Input struct {
	// Server is the server's host, for the person to see who asks.
	Server  string
	Message string
	// Form is the fields to fill; zero for a URL request.
	Form ai.Schema
	// URL is https, or http on loopback for a local server; nil for a
	// form.
	URL *url.URL
}

// Action is a person's answer to an Input.
type Action string

// The actions.
const (
	Accept  Action = "accept"
	Decline Action = "decline"
	Cancel  Action = "cancel"
)

// Reply answers one Input.
type Reply struct {
	Action Action
	// Content is checked against Input.Form before it is sent.
	Content jsontext.Value
}

// The errors of the client.
var (
	// ErrNoServer is a Connect with neither a URL nor Over.
	ErrNoServer = errors.New("mcp: no server: give a URL or pass Over")
	// ErrInput is a server that needs input the client does not give.
	ErrInput = errors.New("mcp: server needs input the client does not give")
	// ErrRounds is a call past MaxRounds input rounds, or past MaxRounds
	// input requests answered in all.
	ErrRounds = errors.New("mcp: too many input rounds")
	// ErrList is a list past the client's limits, or one whose cursor
	// repeats.
	ErrList = errors.New("mcp: list over the client's limits")
	// ErrLegacy is a feature a 2025 server lacks, such as Listen.
	ErrLegacy = errors.New("mcp: the server speaks a 2025 version, which lacks this")
)

// credentialWords name form fields the client never lets Answer fill: a
// form asking for one is declined. A tripwire, not a defence.
var credentialWords = []string{"password", "passwd", "secret", "token", "apikey", "privatekey", "credential", "otp", "pin", "cvv", "ssn", "passcode"}

// maxInputRequests bounds the input requests of one round.
const maxInputRequests = 8

// rounds sends a request that may answer input_required, answering each
// round's requests and sending it again with the answers and the state
// byte for byte as it came, up to MaxRounds rounds and MaxRounds requests
// answered, all within Timeout.
func (c *Client) rounds(ctx context.Context, method, name string, params map[string]any, headers map[string]string, n notices) (jsontext.Value, error) {
	ctx, cancel := context.WithTimeout(ctx, c.sh.cfg.Timeout)
	defer cancel()

	n = c.withCounts(n)
	p := maps.Clone(params)
	for round := 0; ; round++ {
		res, err := c.request(ctx, method, name, p, headers, n)
		if err != nil {
			return nil, err
		}

		// A result with no resultType is complete, as a 2025 server sends.
		var head struct {
			Type     string                  `json:"resultType"`
			Requests map[string]inputRequest `json:"inputRequests"`
			State    jsontext.Value          `json:"requestState"`
		}
		if err := json.Unmarshal(res, &head); err != nil {
			return nil, fmt.Errorf("mcp: %s result does not read: %w", method, err)
		}

		switch head.Type {
		case "", "complete":
			return res, nil
		case "input_required":
		default:
			return nil, fmt.Errorf("mcp: %s result of type %s", method, quote(head.Type))
		}

		// Answer this round, unless it is one too many or asks too much.
		switch {
		case round >= c.sh.cfg.MaxRounds:
			return nil, ErrRounds
		case len(head.Requests) > maxInputRequests:
			return nil, fmt.Errorf("%w: a round asks for %d inputs, over %d", ErrRounds, len(head.Requests), maxInputRequests)
		}

		answers := map[string]any{}
		for key, req := range head.Requests {
			a, err := c.ask(ctx, n, req.Method, req.Params)
			if err != nil {
				return nil, err
			}

			answers[key] = a
		}

		p = maps.Clone(params)
		p["inputResponses"] = answers
		if head.State != nil {
			p["requestState"] = head.State
		}
	}
}

// elicitResult is the answer to elicitation/create.
type elicitResult struct {
	Action  Action         `json:"action"`
	Content jsontext.Value `json:"content,omitzero"`
}

// ask answers one input request of a call, counted with every other the
// call answered: past MaxRounds it is ErrRounds.
func (c *Client) ask(ctx context.Context, n notices, method string, params jsontext.Value) (elicitResult, error) {
	if *n.asked++; *n.asked > c.sh.cfg.MaxRounds {
		return elicitResult{}, ErrRounds
	}

	return c.answer(ctx, method, params)
}

// answer answers one input request: only elicitation/create, with Answer
// set. A form asking for a credential, or a URL the client may not show,
// is declined before Answer runs.
func (c *Client) answer(ctx context.Context, method string, params jsontext.Value) (elicitResult, error) {
	if method != "elicitation/create" || c.sh.answer == nil {
		return elicitResult{}, ErrInput
	}

	// Read the request.
	var p struct {
		Mode    string         `json:"mode"`
		Message string         `json:"message"`
		Schema  jsontext.Value `json:"requestedSchema"`
		URL     string         `json:"url"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return elicitResult{}, fmt.Errorf("mcp: an elicitation request does not read: %w", err)
	}

	in := Input{Server: c.sh.host, Message: clean(p.Message, MaxText)}
	switch p.Mode {
	case "", "form":
		if badForm(p.Schema) {
			return elicitResult{Action: Decline}, nil
		}

		in.Form = ai.RawSchema(cleanForm(p.Schema))
		if in.Form.Err() != nil {
			return elicitResult{Action: Decline}, nil
		}
	case "url":
		u, ok := c.showable(p.URL)
		if !ok {
			return elicitResult{Action: Decline}, nil
		}

		in.URL = u
	default:
		return elicitResult{}, ErrInput
	}

	// Ask, and check a form's answer before it goes.
	r, err := c.sh.answer(ctx, in)
	if err != nil {
		return elicitResult{}, err
	}

	switch r.Action {
	case Accept:
	case Decline, Cancel:
		return elicitResult{Action: r.Action}, nil
	default:
		return elicitResult{}, fmt.Errorf("mcp: Answer gave action %s", quote(string(r.Action)))
	}

	if in.URL != nil {
		return elicitResult{Action: Accept}, nil
	}

	content := r.Content
	if content == nil {
		content = jsontext.Value("{}")
	}

	if err := in.Form.Check(content); err != nil {
		return elicitResult{}, err
	}

	return elicitResult{Action: Accept, Content: content}, nil
}

// flatKeys are the keywords a form's property may have: a flat string,
// number, integer, boolean or enum.
var flatKeys = []string{"type", "title", "description", "default", "enum", "format", "minLength", "maxLength", "minimum", "maximum", "pattern"}

// rootKeys are the keywords a form's root may have.
var rootKeys = []string{"$schema", "type", "title", "description", "properties", "required"}

// badForm reports whether a form schema is declined before Answer: it does
// not parse, its root is not an object of only rootKeys, a property is not a flat string, number, integer, boolean or
// enum, a property's name, enum value, pattern, format or default holds a
// hidden character, or a property's name, title or description names a
// credential.
func badForm(schema jsontext.Value) bool {
	var root map[string]jsontext.Value
	var s struct {
		Type  string                    `json:"type"`
		Props map[string]jsontext.Value `json:"properties"`
	}
	if json.Unmarshal(schema, &root) != nil || json.Unmarshal(schema, &s) != nil || s.Type != "" && s.Type != "object" {
		return true
	}

	// The root is a flat object: no reference, union or other keyword that
	// could bring in properties the checks below never see.
	for k := range root {
		if !slices.Contains(rootKeys, k) {
			return true
		}
	}

	for name, raw := range s.Props {
		var keys map[string]jsontext.Value
		var p struct {
			Type        string           `json:"type"`
			Title       string           `json:"title"`
			Description string           `json:"description"`
			Enum        []jsontext.Value `json:"enum"`
		}
		if json.Unmarshal(raw, &keys) != nil || json.Unmarshal(raw, &p) != nil {
			return true
		}

		// Only flat keywords, a primitive type, enum values primitive.
		for k := range keys {
			if !slices.Contains(flatKeys, k) {
				return true
			}
		}

		if !slices.Contains([]string{"string", "number", "integer", "boolean"}, p.Type) && (p.Type != "" || p.Enum == nil) {
			return true
		}

		for _, v := range p.Enum {
			var text string
			if k := v.Kind(); k != '"' && k != '0' && k != 't' && k != 'f' || k == '"' && (json.Unmarshal(v, &text) != nil || hasHidden(text)) {
				return true
			}
		}

		if hasHidden(name) || !plain(keys["pattern"]) || !plain(keys["format"]) || !plain(keys["default"]) {
			return true
		}

		if credential(name) || credential(p.Title) || credential(p.Description) {
			return true
		}
	}

	return false
}

// cleanForm returns a form schema that badForm passed with the titles and
// descriptions of it and of each property cleaned and cut to
// MaxDescription. Enum labels never reach it: badForm declines them.
func cleanForm(schema jsontext.Value) jsontext.Value {
	texts := func(obj map[string]jsontext.Value) {
		for _, k := range []string{"title", "description"} {
			var t string
			if json.Unmarshal(obj[k], &t) == nil {
				obj[k], _ = json.Marshal(clean(t, MaxDescription))
			}
		}

	}

	var root map[string]jsontext.Value
	_ = json.Unmarshal(schema, &root)
	texts(root)

	var props map[string]map[string]jsontext.Value
	if json.Unmarshal(root["properties"], &props) == nil && props != nil {
		for _, p := range props {
			texts(p)
		}

		root["properties"], _ = json.Marshal(props, json.Deterministic(true))
	}

	out, _ := json.Marshal(root, json.Deterministic(true))

	return out
}

// credential reports whether text, lowered and kept to letters and digits,
// holds one of the credentialWords.
func credential(text string) bool {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}

	n := b.String()

	return slices.ContainsFunc(credentialWords, func(w string) bool { return strings.Contains(n, w) })
}

// showable returns raw parsed when the client may show it: https with no
// user, or http on loopback when the server itself is local.
func (c *Client) showable(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return nil, false
	}

	return u, u.Scheme == "https" || u.Scheme == "http" && c.sh.local && loopback(u.Hostname())
}

// answerLegacy answers a request a server sent in a call's stream, any
// one counted with the call's input requests: past MaxRounds it answers
// an error and returns ErrRounds, which ends the call. Ping gets {}; on a
// legacy call an elicitation is answered by the same rules as an input
// round; any other gets -32601.
func (c *Client) answerLegacy(ctx context.Context, in Incoming, legacy bool, n notices) error {
	var err, end error
	*n.asked++
	switch {
	case *n.asked > c.sh.cfg.MaxRounds:
		end = ErrRounds
		err = in.Answer(ctx, nil, &Error{Code: ErrInternal.Code, Message: "too many input requests"})
	case in.Method == "ping":
		err = in.Answer(ctx, struct{}{}, nil)
	case in.Method == "elicitation/create" && legacy:
		r, aerr := c.answer(ctx, in.Method, in.Params)
		switch {
		case aerr != nil:
			err = in.Answer(ctx, nil, &Error{Code: ErrInternal.Code, Message: "the client cannot answer"})
		default:
			err = in.Answer(ctx, r, nil)
		}
	default:
		err = in.Answer(ctx, nil, ErrNoMethod)
	}

	if err != nil {
		c.sh.log.Warn(ctx, "mcp: an answer to a server's request failed", "server", c.sh.host, "method", quote(in.Method), "error", err.Error())
	}

	return end
}

// throttle passes progress on at most once per progressGap, whatever the
// server says of the total.
type throttle struct {
	mu   sync.Mutex
	last time.Time
	// ended is set once a final note went.
	ended bool
}

// pass reads a progress notice's params and gives it to f, unless one
// went within progressGap; the first final one, whose progress is its
// total, is always given.
func (th *throttle) pass(params jsontext.Value, f func(ProgressNote)) {
	var p progressParams
	if json.Unmarshal(params, &p) != nil {
		return
	}

	th.mu.Lock()
	now := time.Now()
	final := p.Total > 0 && p.Progress >= p.Total && !th.ended
	soon := !final && !th.last.IsZero() && now.Sub(th.last) < progressGap
	if !soon {
		th.last = now
		th.ended = th.ended || final
	}
	th.mu.Unlock()

	if !soon {
		f(ProgressNote{Done: p.Progress, Total: p.Total, Message: clean(p.Message, maxProgressText)})
	}
}
