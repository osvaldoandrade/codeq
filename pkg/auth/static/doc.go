// Package static is the fixed-token auth provider for development and local
// installs. It registers itself as "static" when imported.
//
// Its configuration gives the token its claims. A configuration without the key
// eventTypes gives a token without that claim: Claims.EventTypes is nil, and the
// scopes of the token decide whether it works on tasks. With the key it is a
// list, also for [] and null, and the token claims the commands in the list and
// no other.
package static
