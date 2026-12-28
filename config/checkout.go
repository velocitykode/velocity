package config

// Checkout reports whether a go.mod sits in the working folder or a parent:
// a source checkout, not a server. Load makes the app key only in one.
func Checkout() bool {
	_, ok := findEnv()

	return ok
}
