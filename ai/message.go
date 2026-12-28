package ai

import (
	"encoding/json/v2"
	"slices"
)

// Role is who wrote a message.
type Role string

// The roles.
const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Message is one message of a conversation. It marshals to JSON, so the app
// keeps a conversation in its own table.
type Message struct {
	Role    Role         `json:"role"`
	Text    string       `json:"text,omitzero"`
	Files   []File       `json:"files,omitzero"`
	Calls   []ToolCall   `json:"calls,omitzero"`
	Results []ToolResult `json:"results,omitzero"`
}

// File is an image or a PDF sent with a message, at most AIMaxFile bytes.
type File struct {
	Type string `json:"type"`
	Data []byte `json:"data"`
}

// User returns a user message of text and files.
func User(text string, files ...File) Message {
	return Message{Role: RoleUser, Text: text, Files: files}
}

// Trim returns the newest of msgs whose JSON fits in max bytes, starting on
// a user message, so a tool result never loses its call. It keeps the last
// message even when that alone is bigger.
func Trim(msgs []Message, max int) []Message {
	// Count back from the newest until the next would not fit.
	start, total := len(msgs), 0
	for i, m := range slices.Backward(msgs) {
		b, _ := json.Marshal(m)
		if total+len(b) > max && start < len(msgs) {
			break
		}

		total += len(b)
		start = i
	}

	// Start on a user message.
	for start < len(msgs)-1 && msgs[start].Role != RoleUser {
		start++
	}

	return msgs[start:]
}
