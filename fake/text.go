package fake

import (
	"encoding/base32"
	"encoding/binary"
	"strings"
)

// Sentence returns words random words, the first capitalized, ending in a
// full stop. It panics when words is below 1.
func (f *Faker) Sentence(words int) string {
	if words < 1 {
		panic("fake: Sentence needs at least one word")
	}

	var b strings.Builder
	for i := range words {
		w := Pick(f, lorem...)
		if i == 0 {
			w = strings.ToUpper(w[:1]) + w[1:]
		} else {
			b.WriteByte(' ')
		}

		b.WriteString(w)
	}

	b.WriteByte('.')

	return b.String()
}

// Paragraph returns sentences sentences of 6 to 12 words each, joined by
// spaces. It panics when sentences is below 1.
func (f *Faker) Paragraph(sentences int) string {
	if sentences < 1 {
		panic("fake: Paragraph needs at least one sentence")
	}

	out := make([]string, sentences)
	for i := range out {
		out[i] = f.Sentence(f.Int(6, 12))
	}

	return strings.Join(out, " ")
}

// URL returns an address at example.test with a two-word path, such as
// https://example.test/quiet-river.
func (f *Faker) URL() string {
	return "https://example.test/" + Pick(f, lorem...) + "-" + Pick(f, lorem...)
}

// tokenEncoding is lower-case base32 with no padding.
var tokenEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Token returns a 26-character id in lower-case base32, the shape
// crypto/rand.Text has in lower case, such as
// k3vq7nwzc2fhy5mxatbr4pde6u. Different values of n never give the same
// token. It is not a secret, as the seed and n make it again: never use
// it for a real id. It panics when n is negative.
func (f *Faker) Token(n int) string {
	// Half the bytes are random; the other half are n, mixed by a
	// one-to-one function so tokens look alike.
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], f.r.Uint64())
	binary.BigEndian.PutUint64(b[8:], mix(uint64(count(n, "Token"))))

	return tokenEncoding.EncodeToString(b[:])
}

// mix is SplitMix64's last step: one-to-one on uint64, so different inputs
// give different outputs, with the bits well spread.
func mix(z uint64) uint64 {
	z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
	z = (z ^ z>>27) * 0x94d049bb133111eb

	return z ^ z>>31
}
