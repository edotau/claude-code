package daemon

import "net/http"

// TokenSource returns the session token for the next request, so a client outlives any one token.
type TokenSource func() string

func (t TokenSource) sign(req *http.Request) {
	if t == nil {
		return
	}
	if tok := t(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
}
