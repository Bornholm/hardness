package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// DefaultSessionTimeout is how long an HTTP session may stay without a
// request before its shell is stopped, when HTTPOptions.SessionTimeout is zero.
const DefaultSessionTimeout = 30 * time.Minute

// HTTPOptions configures the streamable HTTP transport.
type HTTPOptions struct {
	// Token is what clients must send as "Authorization: Bearer <token>".
	// Empty lets anyone who reaches the server run scripts: keep that for a
	// loopback address.
	Token string
	// SessionTimeout stops the shell of a session that sent no request for
	// that long. Zero means DefaultSessionTimeout.
	SessionTimeout time.Duration
}

// HTTPHandler serves MCP over streamable HTTP. Each MCP session has a shell
// of its own, stopped when the client ends the session or stays silent for
// the session timeout.
func (s *Server) HTTPHandler(opts HTTPOptions) http.Handler {
	if opts.SessionTimeout <= 0 {
		opts.SessionTimeout = DefaultSessionTimeout
	}
	handler := http.Handler(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp }, &mcp.StreamableHTTPOptions{
		SessionTimeout: opts.SessionTimeout,
	}))
	if opts.Token == "" {
		return handler
	}
	// Hashes have one length, so the comparison tells nothing of the token's.
	want := sha256.Sum256([]byte(opts.Token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		got := sha256.Sum256([]byte(strings.TrimSpace(token)))
		if strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
			handler.ServeHTTP(w, r)
			return
		}
		// Not 401: to an MCP client, 401 means "start OAuth", which this
		// server does not do, and the client then reports a failed OAuth
		// flow instead of a wrong token. 403 reaches the user with this text.
		message := "this server needs the header Authorization: Bearer <token>, with the token set in HARDNESS_MCP_TOKEN"
		if r.Header.Get("Authorization") != "" {
			message = "the bearer token is not the one this server expects"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false) // the message shows <token>
		_ = encoder.Encode(map[string]string{"error": message})
	})
}
