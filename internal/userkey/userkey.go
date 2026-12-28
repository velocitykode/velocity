// Package userkey holds the session key auth puts the user ID under, so
// session can tell a signed-in session without importing auth.
package userkey

// Key is the session key of the signed-in user's ID.
const Key = "auth.user"
