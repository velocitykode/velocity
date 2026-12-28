package mcp

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
)

// Info names a client or a server, as it says of itself. Nothing checks
// it: use it for display and logs, never to decide access.
type Info struct {
	Name, Title, Version, Description, Website string
}

// ClientCaps are the capabilities a client declares on a request: the
// elicitation modes it can show.
type ClientCaps struct {
	Form, URL bool
}

// ServerCaps are the capabilities a server declares in server/discover.
type ServerCaps struct {
	Tools       *ListCaps
	Prompts     *ListCaps
	Resources   *ResourceCaps
	Completions bool
}

// ListCaps says a list is served and whether it sends change notices.
type ListCaps struct{ ListChanged bool }

// ResourceCaps says resources are served, and which notices they send.
type ResourceCaps struct{ Subscribe, ListChanged bool }

// Filter is the change notices a subscriptions/listen asks for, and those
// the server agrees to send.
type Filter struct {
	Tools, Prompts, Resources bool
	URIs                      []string
}

// The protocol versions the server serves: modern ones by each request's
// _meta, legacy ones without a session, newest first.
var (
	modern = []string{Latest}
	legacy = []string{"2025-11-25", "2025-06-18"}
)

// era is the legacy version a transport agreed for requests without a
// modern _meta: HTTP's MCP-Protocol-Version, or the version of stdio's
// initialize; "" for none.
type era string

// infoWire is an Info as JSON.
type infoWire struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitzero"`
	Version     string `json:"version"`
	Description string `json:"description,omitzero"`
	Website     string `json:"websiteUrl,omitzero"`
}

// info returns w as an Info.
func (w *infoWire) info() Info {
	if w == nil {
		return Info{}
	}

	return Info{Name: w.Name, Title: w.Title, Version: w.Version, Description: w.Description, Website: w.Website}
}

// wireOf returns i as JSON.
func wireOf(i Info) infoWire {
	return infoWire{Name: i.Name, Title: i.Title, Version: i.Version, Description: i.Description, Website: i.Website}
}

// metaWire is a request's _meta as JSON.
type metaWire struct {
	Version     *string        `json:"io.modelcontextprotocol/protocolVersion"`
	Client      *infoWire      `json:"io.modelcontextprotocol/clientInfo"`
	Caps        *capsWire      `json:"io.modelcontextprotocol/clientCapabilities"`
	Progress    jsontext.Value `json:"progressToken"`
	Traceparent string         `json:"traceparent"`
	Tracestate  string         `json:"tracestate"`
}

// capsWire is the client capabilities the server reads.
type capsWire struct {
	Elicitation *struct {
		Form jsontext.Value `json:"form"`
		URL  jsontext.Value `json:"url"`
	} `json:"elicitation"`
}

// headWire is the parts of a request's params the core reads.
type headWire struct {
	Meta    *metaWire      `json:"_meta"`
	Name    string         `json:"name"`
	URI     string         `json:"uri"`
	State   string         `json:"requestState"`
	Answers jsontext.Value `json:"inputResponses"`
	// Version is a legacy initialize's protocolVersion.
	Version string `json:"protocolVersion"`
}

// meta is what a request's params say about it.
type meta struct {
	// modern is true when _meta names a protocol version.
	modern  bool
	version string
	client  Info
	// hasCaps is true when _meta declares client capabilities.
	hasCaps bool
	caps    ClientCaps
	// progress is the progress token as JSON, or nil.
	progress                jsontext.Value
	traceparent, tracestate string
	// name and uri are the target: a tool's or prompt's name, a URI.
	name, uri string
	// state and answers are an input round's requestState and
	// inputResponses.
	state   string
	answers jsontext.Value
	// initVersion is the version a legacy initialize asks for.
	initVersion string
}

// target returns the request's target as method acts on it: params.uri
// for resources/read, params.name for tools/call and prompts/get, and for
// any other method its name, else its URI.
func (m meta) target(method string) string {
	switch method {
	case "resources/read":
		return m.uri
	case "tools/call", "prompts/get":
		return m.name
	}

	if m.name != "" {
		return m.name
	}

	return m.uri
}

// spanTarget returns target(method) as a span or an event names it: one
// taken from params.uri, whatever the method, through uriText, so its
// userinfo, query and fragment never reach a trace; a name through
// spanText.
func (m meta) spanTarget(method string) string {
	switch {
	case method == "tools/call", method == "prompts/get":
		return spanText(m.name)
	case method == "resources/read", m.name == "":
		return uriText(m.uri)
	}

	return spanText(m.name)
}

// metaOf reads params, an object or nil. A part of the wrong type, or a
// progress token that is not a string or an integer, is -32602.
func metaOf(params jsontext.Value) (meta, *Error) {
	// Read the parts.
	var h headWire
	if params != nil {
		if err := json.Unmarshal(params, &h); err != nil {
			return meta{}, invalid("invalid params")
		}
	}

	m := meta{name: h.Name, uri: h.URI, state: h.State, answers: h.Answers, initVersion: h.Version}
	if h.Meta == nil {
		return m, nil
	}

	// Read _meta.
	mw := h.Meta
	if mw.Progress != nil && !goodID(mw.Progress) {
		return meta{}, invalid("progressToken must be a string or an integer")
	}

	m.progress, m.traceparent, m.tracestate = mw.Progress, mw.Traceparent, mw.Tracestate
	m.client = mw.Client.info()
	if mw.Version != nil {
		m.modern, m.version = true, *mw.Version
	}

	// An elicitation capability with no mode is form, as 2025-06-18 had it.
	if mw.Caps != nil {
		m.hasCaps = true
		if e := mw.Caps.Elicitation; e != nil {
			m.caps = ClientCaps{Form: e.Form != nil || e.URL == nil, URL: e.URL != nil}
		}
	}

	return m, nil
}

// versionError returns the -32022 error for requested.
func versionError(requested string) *Error {
	data, _ := json.Marshal(struct {
		Supported []string `json:"supported"`
		Requested string   `json:"requested"`
	}{modern, requested})

	return &Error{Code: ErrVersion.Code, Message: ErrVersion.Message, Data: data}
}

// versionOf returns the version a request speaks and whether it is legacy.
// A modern _meta must name a modern version and declare capabilities. With
// none, a legacy initialize, or a request under a legacy hint, is legacy
// while Legacy is on, and refused with -32022 while it is off; anything
// else lacks _meta and is -32602.
func versionOf(m meta, method string, hint era, legacyOn bool) (version string, isLegacy bool, e *Error) {
	// A modern request.
	if m.modern {
		switch {
		case !slices.Contains(modern, m.version):
			return "", false, versionError(m.version)
		case !m.hasCaps:
			return "", false, invalid("_meta lacks io.modelcontextprotocol/clientCapabilities")
		}

		return m.version, false, nil
	}

	// A legacy initialize agrees its version, or the newest legacy one.
	if method == "initialize" {
		switch {
		case m.initVersion == "":
			return "", false, invalid("initialize lacks protocolVersion")
		case !legacyOn:
			return "", false, versionError(m.initVersion)
		case slices.Contains(legacy, m.initVersion):
			return m.initVersion, true, nil
		}

		return legacy[0], true, nil
	}

	// A request under the transport's legacy hint.
	switch {
	case slices.Contains(legacy, string(hint)) && legacyOn:
		return string(hint), true, nil
	case hint != "" && !slices.Contains(modern, string(hint)):
		return "", false, versionError(string(hint))
	}

	return "", false, invalid("_meta lacks io.modelcontextprotocol/protocolVersion")
}

// capsOut is a server's capabilities as JSON.
type capsOut struct {
	Tools       *listOut  `json:"tools,omitzero"`
	Prompts     *listOut  `json:"prompts,omitzero"`
	Resources   *resOut   `json:"resources,omitzero"`
	Completions *struct{} `json:"completions,omitzero"`
}

// listOut is a list's capability as JSON.
type listOut struct {
	ListChanged bool `json:"listChanged,omitzero"`
}

// resOut is the resources capability as JSON.
type resOut struct {
	Subscribe   bool `json:"subscribe,omitzero"`
	ListChanged bool `json:"listChanged,omitzero"`
}

// capsOf returns c as JSON; a legacy client is told of no notices, since
// a sessionless server sends none.
func capsOf(c ServerCaps, isLegacy bool) capsOut {
	var out capsOut
	if c.Tools != nil {
		out.Tools = &listOut{ListChanged: c.Tools.ListChanged && !isLegacy}
	}

	if c.Prompts != nil {
		out.Prompts = &listOut{ListChanged: c.Prompts.ListChanged && !isLegacy}
	}

	if c.Resources != nil {
		out.Resources = &resOut{Subscribe: c.Resources.Subscribe && !isLegacy, ListChanged: c.Resources.ListChanged && !isLegacy}
	}

	if c.Completions {
		out.Completions = &struct{}{}
	}

	return out
}
