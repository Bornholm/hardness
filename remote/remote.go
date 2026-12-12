// Package remote serves host commands over HTTP, for shells that run
// elsewhere, such as in a browser.
//
//	GET  /        lists the commands: [{"name", "description", "stdin"}]
//	POST /{name}  runs one: the body is a hostcmd.Call, the answer a hostcmd.Result
//
// The arguments and the input of a call are chosen by whoever drives the
// shell, a language model for instance: a command must treat them as
// untrusted. The rule for writing one:
//
//   - a command does one thing, decided by its code, and takes from the call
//     only the data of that thing. It never takes from it what to run, which
//     file of the server to open or which internal address to reach;
//   - it validates each argument against what it expects, and refuses the
//     rest instead of passing it on to a shell, a query or a URL;
//   - it bounds what it reads and what it answers, and stops with its context;
//   - what it answers is shown to the model, and goes wherever the model
//     sends it: a command must not answer with a secret of the server.
//
// A server reachable by others than its own pages needs Options.Authorize,
// and Options.CallsPerMinute bounds what one client costs.
package remote

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"mime"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bornholm/hardness/hostcmd"
)

// Command is a command the server runs on behalf of a shell.
type Command struct {
	hostcmd.Info
	Run hostcmd.Func
}

// Options configures a Handler.
type Options struct {
	Commands []Command
	// Timeout bounds one call. Zero means DefaultTimeout.
	Timeout time.Duration
	// MaxRequestBytes bounds the body of a call. Zero means DefaultMaxRequestBytes.
	MaxRequestBytes int64
	// Authorize tells whether a request may list and run the commands. Nil
	// lets every request through. See BearerToken.
	Authorize func(r *http.Request) bool
	// CallsPerMinute bounds the calls of one client, with bursts of up to
	// that many. Zero means no limit.
	CallsPerMinute int
	// Client names who a request counts for in that limit. Nil means the
	// address the request comes from, which is the proxy's behind a proxy.
	// The limit remembers 4096 clients: a name the caller chooses freely,
	// such as a header it sends, lets it start again with a full allowance.
	Client func(r *http.Request) string
}

// BearerToken is an Options.Authorize that accepts the requests carrying
// "Authorization: Bearer <token>".
func BearerToken(token string) func(r *http.Request) bool {
	want := sha256.Sum256([]byte(token))
	return func(r *http.Request) bool {
		scheme, given, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		// Hashes have one length, so the comparison tells nothing of the token's.
		got := sha256.Sum256([]byte(strings.TrimSpace(given)))
		return strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare(got[:], want[:]) == 1
	}
}

// limiter counts the calls of each client.
type limiter struct {
	perMinute float64
	mu        sync.Mutex
	clients   map[string]*allowance
}

type allowance struct {
	tokens float64
	last   time.Time
}

// allow takes one call from the allowance of client.
func (l *limiter) allow(client string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.clients[client]
	if !ok {
		// Clients whose allowance is full again need no entry.
		if len(l.clients) >= 4096 {
			for name, other := range l.clients {
				if other.tokens+now.Sub(other.last).Minutes()*l.perMinute >= l.perMinute {
					delete(l.clients, name)
				}
			}
		}
		// Under a burst of new clients none is full again: the one that
		// called longest ago goes, and gets a full allowance if it returns.
		if len(l.clients) >= 4096 {
			oldest, seen := "", now
			for name, other := range l.clients {
				if !other.last.After(seen) {
					oldest, seen = name, other.last
				}
			}
			delete(l.clients, oldest)
		}
		a = &allowance{tokens: l.perMinute, last: now}
		l.clients[client] = a
	}
	a.tokens = min(l.perMinute, a.tokens+now.Sub(a.last).Minutes()*l.perMinute)
	a.last = now
	if a.tokens < 1 {
		return false
	}
	a.tokens--
	return true
}

const (
	DefaultTimeout         = 20 * time.Second
	DefaultMaxRequestBytes = 8 << 20
)

// NewHandler returns the HTTP handler described in the package comment. Mount
// it with http.StripPrefix when it does not sit at the root.
func NewHandler(opts Options) http.Handler {
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.MaxRequestBytes <= 0 {
		opts.MaxRequestBytes = DefaultMaxRequestBytes
	}
	commands := map[string]Command{}
	infos := make([]hostcmd.Info, 0, len(opts.Commands))
	for _, command := range opts.Commands {
		commands[command.Name] = command
		infos = append(infos, command.Info)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })

	if opts.Client == nil {
		opts.Client = func(r *http.Request) string {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				return r.RemoteAddr
			}
			return host
		}
	}
	calls := &limiter{perMinute: float64(opts.CallsPerMinute), clients: map[string]*allowance{}}
	authorized := func(w http.ResponseWriter, r *http.Request) bool {
		if opts.Authorize == nil || opts.Authorize(r) {
			return true
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "this server needs a token")
		return false
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r) {
			return
		}
		writeJSON(w, http.StatusOK, infos)
	})
	mux.HandleFunc("POST /{name}", func(w http.ResponseWriter, r *http.Request) {
		if !authorized(w, r) {
			return
		}
		if opts.CallsPerMinute > 0 && !calls.allow(opts.Client(r), time.Now()) {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, 60/opts.CallsPerMinute)))
			writeError(w, http.StatusTooManyRequests, fmt.Sprintf("more than %d calls per minute", opts.CallsPerMinute))
			return
		}
		// A page of another site cannot send this content type without the
		// browser asking this server first, which it does not answer.
		if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/json" {
			writeError(w, http.StatusUnsupportedMediaType, "the content type must be application/json")
			return
		}
		name := r.PathValue("name")
		command, ok := commands[name]
		if !ok {
			writeError(w, http.StatusNotFound, fmt.Sprintf("unknown command %q", name))
			return
		}
		var call hostcmd.Call
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, opts.MaxRequestBytes)).Decode(&call); err != nil {
			writeError(w, http.StatusBadRequest, "invalid call: "+err.Error())
			return
		}
		call.Name = name
		// The context ends with the request, so a shell that is interrupted
		// stops the command too, if the command watches its context.
		ctx, cancel := context.WithTimeout(r.Context(), opts.Timeout)
		defer cancel()
		writeJSON(w, http.StatusOK, command.Run(ctx, call))
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value) // the client is gone if this fails
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
