package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"
)

// maxProgressText is the longest text a progress notice carries; longer
// is cut.
const maxProgressText = 256

// progressGap is the least time between two progress notices of a request,
// unless the later one reaches the total.
const progressGap = 100 * time.Millisecond

// progressNote is a notifications/progress message.
type progressNote struct {
	JSONRPC string         `json:"jsonrpc"`
	Method  string         `json:"method"`
	Params  progressParams `json:"params"`
}

// progressParams are a progress notice's params.
type progressParams struct {
	Token    jsontext.Value `json:"progressToken"`
	Progress float64        `json:"progress"`
	Total    float64        `json:"total,omitzero"`
	Message  string         `json:"message,omitzero"`
}

// Progress tells the client how far the request ctx serves has come: done
// of total, 0 when the total is not known, with text for people, cut to
// 256 bytes. It does
// nothing when the client asked for no progress, when done does not grow,
// within 100ms of the last notice, and once the reply is decided.
func Progress(ctx context.Context, done, total float64, text string) error {
	// Outside a request, or without a token, there is no one to tell.
	x := exchangeOf(ctx)
	if x == nil || x.token == nil {
		return nil
	}

	// Hold the lock through the send, so no notice follows the reply.
	x.mu.Lock()
	defer x.mu.Unlock()

	// Skip a notice after the reply, one that does not grow, and one too
	// soon after the last unless it reaches the total.
	now := time.Now()
	switch {
	case x.decided, x.sent && done <= x.done:
		return nil
	case x.sent && now.Sub(x.at) < progressGap && (total <= 0 || done < total):
		return nil
	}

	// Send it; a number JSON cannot hold is an error.
	b, err := json.Marshal(progressNote{JSONRPC: "2.0", Method: "notifications/progress", Params: progressParams{Token: x.token, Progress: done, Total: total, Message: cutText(text, maxProgressText)}})
	if err != nil {
		return err
	}

	x.done, x.at, x.sent = done, now, true

	return x.out.send(ctx, b)
}
