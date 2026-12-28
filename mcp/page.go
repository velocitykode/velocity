package mcp

import (
	"encoding/base64"
	"encoding/binary"
	"slices"
)

// errCursor is the answer to a cursor this server did not make.
var errCursor = invalid("invalid cursor")

// page returns one page of items in the order added; the cursor is the last
// item's position, base64url. Positions only grow and survive replacement.
func page[T any](items []T, pos func(T) uint64, cursor string, size int) ([]T, string, error) {
	// Start after the cursor's position, or at the first item.
	start := 0
	if cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || len(b) != 8 {
			return nil, "", errCursor
		}

		after := binary.BigEndian.Uint64(b)
		start, _ = slices.BinarySearchFunc(items, after, func(t T, p uint64) int {
			if pos(t) <= p {
				return -1
			}

			return 1
		})
	}

	// Take a page; the next cursor names its last item while more follow.
	end := min(start+size, len(items))
	got := items[start:end:end]
	if end == len(items) {
		return got, "", nil
	}

	return got, base64.RawURLEncoding.EncodeToString(binary.BigEndian.AppendUint64(nil, pos(items[end-1]))), nil
}
