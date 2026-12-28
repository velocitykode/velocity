package mail

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	netmail "net/mail"
	"net/textproto"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The limits a message's parts keep to.
const (
	// maxLocal and maxDomain are the longest local part and domain an
	// address may have (RFC 5321 section 4.5.3.1).
	maxLocal  = 64
	maxDomain = 255
	// maxAddr is the longest address, the path's limit less its brackets
	// (RFC 5321 section 4.5.3.1.3).
	maxAddr = 254
	// maxDisplay is the longest display name, in bytes.
	maxDisplay = 256
	// maxSubject is the longest subject, in bytes: one header line (RFC
	// 5322 section 2.1.1).
	maxSubject = 998
	// maxType is the longest attachment type (RFC 6838 section 4.2).
	maxType = 127
	// maxAttachments is the most attachments one message carries.
	maxAttachments = 32
	// rawFactor bounds the To, Cc and Bcc lists as given, repeats
	// included, at this many times MaxRecipients.
	rawFactor = 4
	// maxName is the longest attachment name or type, in bytes, so its
	// header line stays under 998 bytes once encoded (RFC 5322 section 2.1.1).
	maxName = 255
	// maxValue is the longest extra header value, in bytes, for the same reason.
	maxValue = 900
	// maxField is the longest extra header name.
	maxField = 76
	// maxID is the longest Message.ID.
	maxID = 250
	// lineLen is the longest header line folding aims for (RFC 5322 section
	// 2.1.1) and the longest base64 line (RFC 2045 section 6.8).
	lineLen = 76
	// wordText is the most encoded text one encoded word holds: the word is
	// at most 75 bytes, 12 of them its frame (RFC 2047 section 2).
	wordText = 75 - len("=?utf-8?q??=")
)

// reserved are the header fields Send writes itself, and those only a mail
// server writes, which an app could spoof: lower case. Every field that
// starts with one of reservedPrefixes is reserved too.
var reserved = map[string]bool{
	"from": true, "sender": true, "reply-to": true, "to": true, "cc": true, "bcc": true,
	"subject": true, "date": true, "message-id": true, "mime-version": true,
	"received": true, "return-path": true, "authentication-results": true, "dkim-signature": true,
}

// reservedPrefixes start the reserved field families: Content-, ARC- and
// Resent-.
var reservedPrefixes = []string{"content-", "arc-", "resent-"}

// envelope checks msg and returns its envelope: the sender, then To, Cc and
// Bcc. It fails with ErrAddress, ErrHeader or ErrMessage, naming the field,
// never its value.
func envelope(msg Message, max int) (Envelope, error) {
	// Check the sender and every address.
	if msg.From.Addr == "" {
		return Envelope{}, fmt.Errorf("%w: no From, and Config.From is empty", ErrMessage)
	}

	if err := checkAddress(msg.From); err != nil {
		return Envelope{}, fmt.Errorf("%w: From", err)
	}

	// Bound the lists as given, so repeats cannot make the checks and the
	// headers grow past the cap the envelope keeps.
	if n := len(msg.To) + len(msg.Cc) + len(msg.Bcc); n > rawFactor*max || len(msg.ReplyTo) > max {
		return Envelope{}, fmt.Errorf("%w: %d addresses given, over %d", ErrMessage, n+len(msg.ReplyTo), rawFactor*max)
	}

	// Each recipient goes in the envelope once; the domain is matched in
	// any case.
	env := Envelope{From: msg.From.Addr}
	seen := map[string]bool{}
	for _, l := range []struct {
		name string
		as   []Address
	}{{"ReplyTo", msg.ReplyTo}, {"To", msg.To}, {"Cc", msg.Cc}, {"Bcc", msg.Bcc}} {
		for i, a := range l.as {
			if err := checkAddress(a); err != nil {
				return Envelope{}, fmt.Errorf("%w: %s %d", err, l.name, i)
			}

			if k := key(a.Addr); l.name != "ReplyTo" && !seen[k] {
				seen[k] = true
				env.To = append(env.To, a.Addr)
			}
		}
	}

	// Count the recipients.
	if len(env.To) == 0 {
		return Envelope{}, fmt.Errorf("%w: no recipient", ErrMessage)
	}

	if len(env.To) > max {
		return Envelope{}, fmt.Errorf("%w: %d recipients, over MaxRecipients %d", ErrMessage, len(env.To), max)
	}

	// Check the rest of the message.
	if err := checkParts(msg); err != nil {
		return Envelope{}, err
	}

	return env, nil
}

// checkParts checks msg's subject, bodies, extra headers, attachments and
// ID.
func checkParts(msg Message) error {
	// The subject and the bodies.
	if breaks(msg.Subject) || !utf8.ValidString(msg.Subject) || len(msg.Subject) > maxSubject {
		return fmt.Errorf("%w: Subject", ErrHeader)
	}

	if msg.Text == "" && msg.HTML == "" {
		return fmt.Errorf("%w: no Text or HTML", ErrMessage)
	}

	if !utf8.ValidString(msg.Text) || !utf8.ValidString(msg.HTML) {
		return fmt.Errorf("%w: a body is not UTF-8", ErrMessage)
	}

	// The extra headers.
	for name, v := range msg.Headers {
		lower := strings.ToLower(name)
		if !fieldName(name) || reserved[lower] || slices.ContainsFunc(reservedPrefixes, func(p string) bool { return strings.HasPrefix(lower, p) }) {
			return fmt.Errorf("%w: Headers %q is not a name Send lets the app set", ErrHeader, name)
		}

		if len(v) > maxValue || strings.ContainsFunc(v, func(r rune) bool { return r < ' ' || r > '~' }) {
			return fmt.Errorf("%w: Headers %s must be printable ASCII of at most %d bytes", ErrHeader, name, maxValue)
		}
	}

	// The attachments: a name a reader cannot be fooled by and that names
	// no folder, and a type that is one part, not a message or a multipart
	// of its own.
	if len(msg.Attachments) > maxAttachments {
		return fmt.Errorf("%w: %d attachments, over %d", ErrMessage, len(msg.Attachments), maxAttachments)
	}

	for i, a := range msg.Attachments {
		if a.Name == "" || len(a.Name) > maxName || !utf8.ValidString(a.Name) || strings.ContainsFunc(a.Name, badNameRune) {
			return fmt.Errorf("%w: Attachments %d Name", ErrHeader, i)
		}

		if a.Type == "" {
			continue
		}

		mt, _, err := mime.ParseMediaType(a.Type)
		if err != nil || len(a.Type) > maxType || strings.HasPrefix(mt, "multipart/") || strings.HasPrefix(mt, "message/") {
			return fmt.Errorf("%w: Attachments %d Type", ErrHeader, i)
		}
	}

	// The ID.
	if msg.ID != "" && !messageID(msg.ID) {
		return fmt.Errorf("%w: ID", ErrHeader)
	}

	return nil
}

// checkAddress checks that a is one ASCII addr-spec net/mail parses back to
// itself, with no domain literal, and a display name with no CR, LF or NUL.
func checkAddress(a Address) error {
	// The name and the address hold no line break, and the address is
	// printable ASCII.
	if breaks(a.Name) || !utf8.ValidString(a.Name) || len(a.Name) > maxDisplay || len(a.Addr) > maxAddr || strings.ContainsFunc(a.Addr, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return ErrAddress
	}

	// It parses back to itself, so no name or comment rides in it.
	p, err := netmail.ParseAddress(a.Addr)
	if err != nil || p.Address != a.Addr || p.Name != "" {
		return ErrAddress
	}

	// Its parts fit, and its domain is a name.
	i := strings.LastIndexByte(a.Addr, '@')
	local, domain := a.Addr[:i], a.Addr[i+1:]
	if len(local) > maxLocal || len(domain) > maxDomain || strings.HasPrefix(domain, "[") {
		return ErrAddress
	}

	return nil
}

// breaks reports whether s holds CR, LF or NUL.
func breaks(s string) bool { return strings.ContainsAny(s, "\r\n\x00") }

// badNameRune reports whether r may not be in an attachment name: a control
// or format character, such as U+202E that turns text around, or a path
// separator.
func badNameRune(r rune) bool {
	return r < ' ' || r == 0x7f || r == '/' || r == '\\' || unicode.Is(unicode.Cf, r)
}

// key returns addr with its domain in lower case, to match a repeat.
func key(addr string) string {
	i := strings.LastIndexByte(addr, '@')

	return addr[:i] + strings.ToLower(addr[i:])
}

// fieldName reports whether s is a header field name: printable ASCII
// without a colon (RFC 5322 section 2.2), of at most maxField bytes.
func fieldName(s string) bool {
	if s == "" || len(s) > maxField {
		return false
	}

	return !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' || r == ':' })
}

// messageID reports whether s is a Message-ID without its brackets: atext
// and dots, one @ with text each side (RFC 5322 section 3.6.4).
func messageID(s string) bool {
	left, right, ok := strings.Cut(s, "@")
	if !ok || left == "" || right == "" || len(s) > maxID {
		return false
	}

	return !strings.ContainsFunc(left+right, func(r rune) bool { return !atext(r) && r != '.' })
}

// atext reports whether r is an atext character (RFC 5322 section 3.2.3).
func atext(r rune) bool {
	return 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune("!#$%&'*+-/=?^_`{|}~", r)
}

// domains returns the domains of to, lower case, sorted, each once.
func domains(to []string) []string {
	ds := make([]string, 0, len(to))
	for _, a := range to {
		ds = append(ds, strings.ToLower(a[strings.LastIndexByte(a, '@')+1:]))
	}

	slices.Sort(ds)

	return slices.Compact(ds)
}

// build returns msg as an RFC 5322 message dated now, with CRLF line ends.
// msg is checked.
func build(msg Message, now time.Time) []byte {
	// The header: date, id, addresses, subject, extra fields.
	var b bytes.Buffer
	b.WriteString(fold("Date", now.Format(time.RFC1123Z)))
	id := msg.ID
	if id == "" {
		id = rand.Text() + "@" + msg.From.Addr[strings.LastIndexByte(msg.From.Addr, '@')+1:]
	}

	b.WriteString(fold("Message-ID", "<"+id+">"))
	for _, l := range []struct {
		name string
		as   []Address
	}{{"From", []Address{msg.From}}, {"Reply-To", msg.ReplyTo}, {"To", msg.To}, {"Cc", msg.Cc}} {
		if len(l.as) > 0 {
			b.WriteString(fold(l.name, addressList(l.as)))
		}
	}

	if msg.Subject != "" {
		b.WriteString(fold("Subject", unstructured(msg.Subject)))
	}

	for _, name := range slices.Sorted(maps.Keys(msg.Headers)) {
		b.WriteString(fold(name, msg.Headers[name]))
	}

	b.WriteString("MIME-Version: 1.0\r\n")

	// The body.
	writeLeaf(&b, body(msg))

	return b.Bytes()
}

// addressList returns as for an address header: each address, comma
// separated.
func addressList(as []Address) string {
	parts := make([]string, len(as))
	for i, a := range as {
		parts[i] = "<" + a.Addr + ">"
		if a.Name != "" {
			parts[i] = phrase(a.Name) + " " + parts[i]
		}
	}

	return strings.Join(parts, ", ")
}

// plain reports whether s can go into a header as it is: printable ASCII,
// no word longer than a line, and nothing that reads as an encoded word.
func plain(s string) bool {
	if strings.Contains(s, "=?") || strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r > '~' }) {
		return false
	}

	return !slices.ContainsFunc(strings.Split(s, " "), func(w string) bool { return len(w) > lineLen })
}

// unstructured returns s for the Subject: as it is when plain, else as
// encoded words (RFC 2047).
func unstructured(s string) string {
	if plain(s) {
		return s
	}

	return encodeWords(s)
}

// phrase returns a display name: as it is when it is atext and spaces, a
// quoted string when plain, else encoded words (RFC 5322 section 3.2.5).
func phrase(s string) string {
	switch {
	case !plain(s):
		return encodeWords(s)
	case !strings.ContainsFunc(s, func(r rune) bool { return !atext(r) && r != ' ' }):
		return s
	}

	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// encodeWords returns s as Q encoded words of at most 75 bytes each,
// space separated, never splitting a character. Only letters and digits
// stay as they are, so a word is safe in a phrase (RFC 2047 section 5).
func encodeWords(s string) string {
	var words []string
	var w strings.Builder
	for _, r := range s {
		// Encode the character.
		var enc string
		switch {
		case 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9':
			enc = string(r)
		case r == ' ':
			enc = "_"
		default:
			enc = hexBytes(string(r))
		}

		// Start a new word when this one is full.
		if w.Len()+len(enc) > wordText {
			words = append(words, "=?utf-8?q?"+w.String()+"?=")
			w.Reset()
		}

		w.WriteString(enc)
	}

	words = append(words, "=?utf-8?q?"+w.String()+"?=")

	return strings.Join(words, " ")
}

// hexBytes returns each byte of s as =XX.
func hexBytes(s string) string {
	var b strings.Builder
	for i := range len(s) {
		fmt.Fprintf(&b, "=%02X", s[i])
	}

	return b.String()
}

// fold returns the header line name: value, folded at spaces so a line
// keeps to lineLen bytes where a space allows (RFC 5322 section 2.2.3).
func fold(name, value string) string {
	var b strings.Builder
	b.WriteString(name + ":")
	n := b.Len()
	for w := range strings.SplitSeq(value, " ") {
		if w != "" && n+1+len(w) > lineLen && n > len(name)+1 {
			b.WriteString("\r\n")
			n = 0
		}

		b.WriteString(" " + w)
		n += 1 + len(w)
	}

	b.WriteString("\r\n")

	return b.String()
}

// leaf is one MIME entity: its header fields and its content.
type leaf struct {
	// h is the header fields, canonical keys.
	h textproto.MIMEHeader
	// write writes the content.
	write func(w io.Writer)
}

// body returns msg's body: one text part, the two as alternatives, and
// inside a mixed part with the attachments when there are any.
func body(msg Message) leaf {
	// The text and HTML alternatives, the preferred one last (RFC 2046
	// section 5.1.4).
	var alts []leaf
	if msg.Text != "" {
		alts = append(alts, textLeaf("text/plain", msg.Text))
	}

	if msg.HTML != "" {
		alts = append(alts, textLeaf("text/html", msg.HTML))
	}

	content := alts[0]
	if len(alts) == 2 {
		content = multi("multipart/alternative", alts)
	}

	if len(msg.Attachments) == 0 {
		return content
	}

	// The attachments after it (RFC 2046 section 5.1.3).
	parts := []leaf{content}
	for _, a := range msg.Attachments {
		parts = append(parts, fileLeaf(a))
	}

	return multi("multipart/mixed", parts)
}

// textLeaf returns s as a UTF-8 part of typ in quoted-printable, which
// keeps lines under 77 bytes and ends them with CRLF (RFC 2045 section 6.7).
func textLeaf(typ, s string) leaf {
	h := textproto.MIMEHeader{
		"Content-Type":              {mime.FormatMediaType(typ, map[string]string{"charset": "utf-8"})},
		"Content-Transfer-Encoding": {"quoted-printable"},
	}

	return leaf{h: h, write: func(w io.Writer) {
		q := quotedprintable.NewWriter(w)
		io.WriteString(q, s)
		q.Close()
	}}
}

// fileLeaf returns a as an attachment part in base64; its name goes in
// RFC 2231 form when it is not ASCII.
func fileLeaf(a Attachment) leaf {
	typ := a.Type
	if typ == "" {
		typ = http.DetectContentType(a.Data)
	}

	typ, params, _ := mime.ParseMediaType(typ)
	params["name"] = a.Name
	h := textproto.MIMEHeader{
		"Content-Type":              {mime.FormatMediaType(typ, params)},
		"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": a.Name})},
		"Content-Transfer-Encoding": {"base64"},
	}

	return leaf{h: h, write: func(w io.Writer) {
		ls := &lines{w: w}
		enc := base64.NewEncoder(base64.StdEncoding, ls)
		enc.Write(a.Data)
		enc.Close()
		if ls.n > 0 {
			io.WriteString(w, "\r\n")
		}
	}}
}

// multi returns parts as one multipart entity of typ.
func multi(typ string, parts []leaf) leaf {
	// The boundary starts with =_, which neither quoted-printable nor base64
	// can make, so no content holds it.
	boundary := "=_" + rand.Text()
	h := textproto.MIMEHeader{"Content-Type": {mime.FormatMediaType(typ, map[string]string{"boundary": boundary})}}

	return leaf{h: h, write: func(w io.Writer) {
		mw := multipart.NewWriter(w)
		mw.SetBoundary(boundary)
		for _, p := range parts {
			pw, _ := mw.CreatePart(p.h)
			p.write(pw)
		}

		mw.Close()
	}}
}

// writeLeaf writes l's header fields, sorted, a blank line and its content.
func writeLeaf(w io.Writer, l leaf) {
	for _, k := range slices.Sorted(maps.Keys(l.h)) {
		io.WriteString(w, k+": "+l.h.Get(k)+"\r\n")
	}

	io.WriteString(w, "\r\n")
	l.write(w)
}

// lines breaks what it writes into lines of lineLen bytes with CRLF.
type lines struct {
	// w is where the lines go.
	w io.Writer
	// n is the bytes on the current line.
	n int
}

// Write writes p, breaking it into lines.
func (l *lines) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		k := min(lineLen-l.n, len(p))
		l.w.Write(p[:k])
		l.n += k
		p = p[k:]
		if l.n == lineLen {
			io.WriteString(l.w, "\r\n")
			l.n = 0
		}
	}

	return total, nil
}
