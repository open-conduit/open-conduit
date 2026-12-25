package github

import "net/http"

// UseHTTP has the clients of the connections bindings name go out over h.
func (x *Extension) UseHTTP(h *http.Client) { x.clients.UseHTTP(h) }
