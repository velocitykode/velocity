package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"strings"

	"go.vel.build/velocity/ai"
)

// Prompt is a message template a person picks in the client, such as a
// slash command.
type Prompt struct {
	Name, Title, Description string
	Args                     []Arg
	Scopes                   []string
	// Get returns the messages for args, of user or assistant role; Files
	// go as images, or as embedded blobs when not an image.
	Get      func(ctx context.Context, args map[string]string) ([]ai.Message, error)
	Complete func(ctx context.Context, arg, value string, known map[string]string) ([]string, error)
}

// Arg is one argument of a prompt.
type Arg struct {
	Name, Title, Description string
	// Optional makes it not required; the zero value is required.
	Optional bool
}

// prompt is a Prompt as the server keeps it.
type prompt struct {
	Prompt
	pos  uint64
	wire jsontext.Value
}

// promptWire is a prompt in prompts/list.
type promptWire struct {
	Name        string    `json:"name"`
	Title       string    `json:"title,omitzero"`
	Description string    `json:"description,omitzero"`
	Args        []argWire `json:"arguments,omitzero"`
}

// argWire is a prompt's argument in prompts/list.
type argWire struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitzero"`
	Description string `json:"description,omitzero"`
	Required    bool   `json:"required"`
}

// Prompts adds prompts.
func (s *Server) Prompts(ps ...Prompt) error {
	err := s.change(func(c *catalog) error {
		for _, p := range ps {
			// Check the prompt and its arguments.
			switch {
			case !validName(p.Name, 128, true):
				return fmt.Errorf("mcp: bad prompt name %q: use 1 to 128 letters, digits, _, - or .", p.Name)
			case c.prompts[p.Name] != nil:
				return fmt.Errorf("mcp: prompt %s is added twice", p.Name)
			case p.Get == nil:
				return fmt.Errorf("mcp: prompt %s has no Get", p.Name)
			}

			if err := checkScopes("prompt "+p.Name, p.Scopes); err != nil {
				return err
			}

			w := promptWire{Name: p.Name, Title: p.Title, Description: p.Description}
			seen := map[string]bool{}
			for _, a := range p.Args {
				if a.Name == "" || seen[a.Name] {
					return fmt.Errorf("mcp: prompt %s: argument %q is empty or named twice", p.Name, a.Name)
				}

				seen[a.Name] = true
				w.Args = append(w.Args, argWire{Name: a.Name, Title: a.Title, Description: a.Description, Required: !a.Optional})
			}

			// Keep it with its list entry.
			p.Scopes, p.Args = cloneScopes(p.Scopes), append([]Arg(nil), p.Args...)
			b, _ := json.Marshal(w)
			pr := &prompt{Prompt: p, pos: s.pos(), wire: b}
			c.promptList = append(c.promptList, pr)
			c.prompts[p.Name] = pr
			c.completes = c.completes || p.Complete != nil
		}

		return nil
	})
	if err != nil {
		return err
	}

	s.deliver(Change{Kind: KindPrompt})

	return nil
}

// promptKey is the context key of the prompt the prompts/get gate found.
type promptKey struct{}

// promptCall is a prompts/get request after its gate.
type promptCall struct {
	p    *prompt
	args map[string]string
}

// findPrompt returns prompt name when Allow passes it and the credential
// holds its scopes; unknown and refused answer the same.
func (s *Server) findPrompt(ctx context.Context, name string) (*prompt, error) {
	allow, err := s.allowOf(ctx)
	if err != nil {
		return nil, err
	}

	p := s.cat.Load().prompts[name]
	if p == nil || !allow(Feature{Kind: KindPrompt, Name: name}) {
		return nil, invalid("unknown prompt: " + spanText(name))
	}

	return p, need(ctx, p.Scopes)
}

// promptGate finds the prompt and checks its required arguments.
func (s *Server) promptGate(ctx context.Context, params jsontext.Value) (context.Context, error) {
	// Read the request.
	var in struct {
		Name string            `json:"name"`
		Args map[string]string `json:"arguments"`
	}
	if params != nil {
		if err := json.Unmarshal(params, &in); err != nil {
			return ctx, invalid("invalid params")
		}
	}

	// Find the prompt; each required argument must be there.
	p, err := s.findPrompt(ctx, in.Name)
	if err != nil {
		return ctx, err
	}

	for _, a := range p.Args {
		if _, ok := in.Args[a.Name]; !ok && !a.Optional {
			return ctx, invalid("missing argument: " + a.Name)
		}
	}

	if in.Args == nil {
		in.Args = map[string]string{}
	}

	return context.WithValue(ctx, promptKey{}, promptCall{p: p, args: in.Args}), nil
}

// promptMessage is one message of a prompts/get result.
type promptMessage struct {
	Role    ai.Role `json:"role"`
	Content Content `json:"content"`
}

// getPrompt serves prompts/get after its gate.
func (s *Server) getPrompt(ctx context.Context, _ jsontext.Value) (any, error) {
	pc := ctx.Value(promptKey{}).(promptCall)
	msgs, err := pc.p.Get(ctx, pc.args)
	if err != nil {
		return nil, err
	}

	// Each message's text, then each file, as its own message.
	out := []promptMessage{}
	for i, m := range msgs {
		if m.Role != ai.RoleUser && m.Role != ai.RoleAssistant || len(m.Calls) > 0 || len(m.Results) > 0 {
			return nil, fmt.Errorf("mcp: prompt %s message %d is of role %q or holds tool calls; a prompt gives user and assistant text and files", pc.p.Name, i, m.Role)
		}

		if m.Text != "" {
			out = append(out, promptMessage{Role: m.Role, Content: Text(m.Text)})
		}

		for j, f := range m.Files {
			c := Image(f.Type, f.Data)
			if !strings.HasPrefix(f.Type, "image/") {
				c = Content{Type: "resource", Resource: &Contents{URI: fmt.Sprintf("prompt://%s/%d/%d", pc.p.Name, i, j), MIME: f.Type, Blob: f.Data}}
			}

			out = append(out, promptMessage{Role: m.Role, Content: c})
		}
	}

	return struct {
		Description string          `json:"description,omitzero"`
		Messages    []promptMessage `json:"messages"`
	}{pc.p.Description, out}, nil
}

// maxCompletions is the most values a completion result carries.
const maxCompletions = 100

// completeKey is the context key of what completion/complete completes.
type completeKey struct{}

// completeCall is a completion/complete request after its gate.
type completeCall struct {
	complete   func(ctx context.Context, arg, value string, known map[string]string) ([]string, error)
	arg, value string
	known      map[string]string
}

// completeGate finds the prompt or template the request completes an
// argument of, as prompts/get and resources/read find them.
func (s *Server) completeGate(ctx context.Context, params jsontext.Value) (context.Context, error) {
	// Read the request.
	var in struct {
		Ref struct {
			Type string `json:"type"`
			Name string `json:"name"`
			URI  string `json:"uri"`
		} `json:"ref"`
		Arg struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"argument"`
		Context struct {
			Args map[string]string `json:"arguments"`
		} `json:"context"`
	}
	if params != nil {
		if err := json.Unmarshal(params, &in); err != nil {
			return ctx, invalid("invalid params")
		}
	}

	cc := completeCall{arg: in.Arg.Name, value: in.Arg.Value, known: in.Context.Args}
	if cc.known == nil {
		cc.known = map[string]string{}
	}

	// Find what it completes.
	switch in.Ref.Type {
	case "ref/prompt":
		p, err := s.findPrompt(ctx, in.Ref.Name)
		if err != nil {
			return ctx, err
		}

		cc.complete = p.Complete
	case "ref/resource":
		allow, err := s.allowOf(ctx)
		if err != nil {
			return ctx, err
		}

		t := s.cat.Load().templates[in.Ref.URI]
		if t == nil || !allow(Feature{Kind: KindTemplate, Name: t.URI}) {
			return ctx, errNotFound
		}

		if err := need(ctx, t.Scopes); err != nil {
			return ctx, err
		}

		// Complete sees only the template's variables, checked by Can.
		known, err := t.known(ctx, cc.known)
		if err != nil {
			return ctx, err
		}

		cc.complete, cc.known = t.Complete, known
	default:
		return ctx, invalid("ref type must be ref/prompt or ref/resource")
	}

	return context.WithValue(ctx, completeKey{}, cc), nil
}

// complete serves completion/complete after its gate: the first 100
// values, with the total and whether more were cut.
func (s *Server) complete(ctx context.Context, _ jsontext.Value) (any, error) {
	cc := ctx.Value(completeKey{}).(completeCall)

	// Ask for the values; a feature with no Complete has none.
	values := []string{}
	if cc.complete != nil {
		got, err := cc.complete(ctx, cc.arg, cc.value, cc.known)
		if err != nil {
			return nil, err
		}

		values = append(values, got...)
	}

	type completion struct {
		Values  []string `json:"values"`
		Total   int      `json:"total"`
		HasMore bool     `json:"hasMore"`
	}

	return struct {
		Completion completion `json:"completion"`
	}{completion{Values: values[:min(len(values), maxCompletions)], Total: len(values), HasMore: len(values) > maxCompletions}}, nil
}

// known returns the template's variables among the client's known
// arguments, the rest dropped. When it has any and a Can, Can must pass
// them, given the template's URI with them filled in: a value that does not
// fit its variable, or that Can refuses, is not found, as a read is.
func (t *template) known(ctx context.Context, args map[string]string) (map[string]string, error) {
	// Keep the template's variables.
	vars := map[string]string{}
	for _, v := range t.vars {
		if a, ok := args[v]; ok {
			vars[v] = a
		}
	}

	if len(vars) == 0 || t.Can == nil {
		return vars, nil
	}

	// Fill them in; the rest stay as written.
	pairs := make([]string, 0, 4*len(vars))
	for v, a := range vars {
		pairs = append(pairs, "{"+v+"}", a, "{+"+v+"}", a)
	}

	uri := strings.NewReplacer(pairs...).Replace(t.URI)

	// Each value must fit its variable, and Can must pass them.
	got, ok := t.match(uri)
	for v, a := range vars {
		ok = ok && got[v] == a
	}

	if !ok || t.Can(ctx, uri, maps.Clone(vars)) != nil {
		return nil, errNotFound
	}

	return vars, nil
}
