// Package probtext lets packages read the text of a problem.New error
// without the errors that wrap it.
package probtext

// Of returns the text of err when it is a problem.New error; problem sets
// it in init.
var Of func(err error) (string, bool)
