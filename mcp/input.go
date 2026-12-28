package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"time"
)

// The bounds of a sealed requestState.
const (
	// purposeState is the crypt purpose of a sealed requestState.
	purposeState = "mcp:state"
	// maxState is the longest requestState the server makes or reads.
	maxState = 16 << 10
)

// The reasons input required cannot be answered; each is a server error.
var (
	errNoKey     = errors.New("mcp: input required needs the app's key")
	errStateSize = errors.New("mcp: sealed request state over 16 KiB")
	errNoAsk     = errors.New("mcp: input required on a method that cannot ask")
	errAskMethod = errors.New("mcp: input request the core cannot check")
)

// errState is the answer to a requestState that does not open, or is not
// this request's, this caller's or still fresh.
var errState = invalid("invalid request state")

// inputRequest is one question in an input_required result, such as an
// elicitation/create request.
type inputRequest struct {
	Method string         `json:"method"`
	Params jsontext.Value `json:"params"`
}

// inputNeeded is the error askInput returns: the questions, and the data
// the next round gets back.
type inputNeeded struct {
	requests map[string]inputRequest
	data     []byte
}

// Error says input is required.
func (*inputNeeded) Error() string { return "mcp: input required" }

// askInput returns the error a handler returns to answer input_required:
// the server asks requests, keyed by the handler's names, and seals data
// into the requestState the retry brings back.
func askInput(requests map[string]inputRequest, data []byte) error {
	return &inputNeeded{requests: requests, data: data}
}

// roundOf returns the answers of the retry ctx serves, and the data the
// last round sealed; nil for a first try, or a retry without a good
// requestState.
func roundOf(ctx context.Context) (responses map[string]jsontext.Value, data []byte) {
	x := exchangeOf(ctx)
	if x == nil {
		return nil, nil
	}

	return x.answers, x.data
}

// sealed is what a requestState holds, bound to one caller, method and
// params until it expires.
type sealed struct {
	Caller  string `json:"c"`
	Method  string `json:"m"`
	Digest  []byte `json:"h"`
	Expires int64  `json:"e"`
	Data    []byte `json:"d,omitzero"`
}

// digestOf returns the SHA-256 of params in RFC 8785 form, integers kept
// exact, without _meta, inputResponses and requestState, which differ
// between rounds. params passed metaOf, so it is an object or nil, and
// nothing here fails.
func digestOf(params jsontext.Value) []byte {
	// Drop the parts a retry changes.
	var m map[string]jsontext.Value
	_ = json.Unmarshal(params, &m)
	delete(m, "_meta")
	delete(m, "inputResponses")
	delete(m, "requestState")

	// Hash the canonical form, integers as written: RFC 8785 would round
	// them to float64, so 9007199254740993 would match 9007199254740992.
	b, _ := json.Marshal(m)
	v := jsontext.Value(b)
	_ = v.Canonicalize(jsontext.CanonicalizeRawInts(false))
	sum := sha256.Sum256(v)

	return sum[:]
}

// seal returns data sealed into a requestState for x's caller, method and
// params, lasting StateTTL.
func (d *dispatcher) seal(x *exchange, data []byte) (string, error) {
	// Without the app's key there is no state, never an unsigned one.
	if d.keys == nil {
		return "", errNoKey
	}

	// Seal the bindings with the data.
	plain, _ := json.Marshal(sealed{Caller: x.caller, Method: x.req.Method, Digest: digestOf(x.params), Expires: time.Now().Add(d.cfg.StateTTL).UnixMilli(), Data: data})
	s, err := d.keys.Encrypt(purposeState, plain)
	if err != nil {
		return "", err
	}

	if len(s) > maxState {
		return "", errStateSize
	}

	return s, nil
}

// unseal opens the requestState of m into x's round, refusing one that
// does not open or is not bound to x.
func (d *dispatcher) unseal(x *exchange, m meta) error {
	// Open it.
	if len(m.state) > maxState || d.keys == nil {
		return errState
	}

	plain, err := d.keys.Decrypt(purposeState, m.state)
	if err != nil {
		return errState
	}

	var s sealed
	if json.Unmarshal(plain, &s) != nil {
		return errState
	}

	// Check each binding.
	if s.Caller != x.caller || s.Method != x.req.Method || !bytes.Equal(s.Digest, digestOf(x.params)) || time.Now().UnixMilli() >= s.Expires {
		return errState
	}

	// Read the answers.
	if m.answers != nil {
		if json.Unmarshal(m.answers, &x.answers) != nil {
			return invalid("inputResponses must be an object")
		}
	}

	x.data = s.Data

	return nil
}

// missingCaps returns the -32021 error for the capabilities requests need
// and caps lacks, or nil when it has them all. It fails on a request the
// core cannot check.
func missingCaps(caps ClientCaps, requests map[string]inputRequest) (*Error, error) {
	// Collect the elicitation modes missing.
	var form, url bool
	for _, r := range requests {
		var p struct {
			Mode string `json:"mode"`
		}
		if r.Method != "elicitation/create" || json.Unmarshal(r.Params, &p) != nil {
			return nil, errAskMethod
		}

		switch p.Mode {
		case "", "form":
			form = form || !caps.Form
		case "url":
			url = url || !caps.URL
		default:
			return nil, errAskMethod
		}
	}

	if !form && !url {
		return nil, nil
	}

	// Name them as capabilities.
	type mode struct{}
	var need struct {
		Required struct {
			Elicitation struct {
				Form *mode `json:"form,omitzero"`
				URL  *mode `json:"url,omitzero"`
			} `json:"elicitation"`
		} `json:"requiredCapabilities"`
	}
	if form {
		need.Required.Elicitation.Form = &mode{}
	}

	if url {
		need.Required.Elicitation.URL = &mode{}
	}

	data, _ := json.Marshal(need)

	return &Error{Code: ErrNeedsCapability.Code, Message: ErrNeedsCapability.Message, Data: data}, nil
}

// inputResult is an input_required result, before its _meta.
type inputResult struct {
	Requests map[string]inputRequest `json:"inputRequests,omitzero"`
	State    string                  `json:"requestState"`
}
