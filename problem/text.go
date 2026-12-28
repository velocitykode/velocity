package problem

import "go.vel.build/velocity/internal/probtext"

// init lets packages read a New error's own text, without the errors that
// wrap it.
func init() { probtext.Of = text }

// text returns err's own text when New made it.
func text(err error) (string, bool) {
	s, ok := err.(*sentinel)
	if !ok {
		return "", false
	}

	return s.text, true
}
