package disposition

import "testing"

// TestOf checks which types show inline and the name each download gets.
func TestOf(t *testing.T) {
	for _, tt := range []struct {
		key, typ, want string
	}{
		{"avatars/a1", "image/png", `inline; filename="a1"`},
		{"a", "image/jpeg", `inline; filename="a"`},
		{"a", " Image/WebP ; q=1", `inline; filename="a"`},
		{"a", "image/avif", `inline; filename="a"`},
		{"a", "image/svg+xml", `attachment; filename="a"`},
		{"a", "IMAGE/SVG", `attachment; filename="a"`},
		{"a", "image/tiff", `attachment; filename="a"`},
		{"a", "image/", `attachment; filename="a"`},
		{"a", "image", `attachment; filename="a"`},
		{"a", "image/png, text/html", `attachment; filename="a"`},
		{"a", "image/png,text/html;charset=utf-8", `attachment; filename="a"`},
		{"a", `image/png; x="a,b"`, `attachment; filename="a"`},
		{"docs/b.pdf", "application/pdf", `attachment; filename="b.pdf"`},
		{"a", "text/html; charset=utf-8", `attachment; filename="a"`},
		{"a", "", `attachment; filename="a"`},
	} {
		if got := Of(tt.key, tt.typ); got != tt.want {
			t.Errorf("Of(%q, %q) = %s, want %s", tt.key, tt.typ, got, tt.want)
		}
	}
}

// TestType checks the normal form and the types that fall back to bytes.
func TestType(t *testing.T) {
	for typ, want := range map[string]string{
		"image/png":                 "image/png",
		" IMAGE/PNG ; Charset=X":    "image/png; charset=X",
		"text/plain; charset=utf-8": "text/plain; charset=utf-8",
		"":                          "application/octet-stream",
		"image/png, text/html":      "application/octet-stream",
		"image/png;;":               "application/octet-stream",
		"text/html\r\nX-Evil: 1":    "application/octet-stream",
		"image/png; a=\"b\r\nc\"":   "application/octet-stream",
	} {
		if got := Type(typ); got != want {
			t.Errorf("Type(%q) = %q, want %q", typ, got, want)
		}
	}
}
