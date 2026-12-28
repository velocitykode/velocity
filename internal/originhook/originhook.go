// Package originhook lets packages above web read the origins a router
// trusts, without web's internals: mcp checks an Origin header against
// them.
package originhook

// Trusted returns the origins router, a *web.Router, trusts, as written;
// none for a nil router. web sets it in init.
var Trusted func(router any) []string
