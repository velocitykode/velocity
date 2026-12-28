// Package problem gives errors a class that app code can branch on. A class
// is an error value, so errors.Is(err, problem.NotFound) asks for it through
// any wrapping, and errors.AsType[*problem.Class](err) finds the class err has.
// [Fields] is an Invalid error that names each input field that breaks a rule.
package problem

// Class is a class of error, such as NotFound.
type Class struct {
	// name is what the class prints.
	name string
	// status is the HTTP status code.
	status int
}

// Error returns the class name, such as "not found".
func (c *Class) Error() string { return c.name }

// Status returns the HTTP status code, such as 404.
func (c *Class) Status() int { return c.status }

// The classes an app error can belong to.
var (
	// Invalid is for input that breaks a rule.
	Invalid = &Class{"invalid", 422}
	// NotFound is for a thing that does not exist.
	NotFound = &Class{"not found", 404}
	// MethodNotAllowed is for a request whose method the resource does not
	// take.
	MethodNotAllowed = &Class{"method not allowed", 405}
	// TooLarge is for a request body over the size limit.
	TooLarge = &Class{"too large", 413}
	// UnsupportedMediaType is for a request body of a type the route does
	// not take.
	UnsupportedMediaType = &Class{"unsupported media type", 415}
	// Conflict is for valid input the current state forbids.
	Conflict = &Class{"conflict", 409}
	// Unauthenticated is for a caller that is not known.
	Unauthenticated = &Class{"unauthenticated", 401}
	// Forbidden is for a known caller without the permission.
	Forbidden = &Class{"forbidden", 403}
	// CrossOrigin is for a write another origin's page sent.
	CrossOrigin = &Class{"cross origin", 403}
	// TooManyRequests is for a caller over a rate limit.
	TooManyRequests = &Class{"too many requests", 429}
	// Unavailable is for a dependency that cannot be reached.
	Unavailable = &Class{"unavailable", 503}
)

// sentinel is the error New returns.
type sentinel struct {
	// class is the class the error belongs to.
	class *Class
	// text is the message.
	text string
}

// Error returns the message.
func (s *sentinel) Error() string { return s.text }

// Unwrap returns the class, so errors.Is and errors.AsType find it.
func (s *sentinel) Unwrap() error { return s.class }

// New returns an error with text. errors.Is matches it and its class. It
// panics if class is nil.
func New(class *Class, text string) error {
	// Refuse an error without a class.
	if class == nil {
		panic("problem: New with a nil class")
	}

	return &sentinel{class, text}
}
