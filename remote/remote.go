// Package remote serves host commands over HTTP, for shells that run
// elsewhere, such as in a browser.
//
//	GET  /        lists the commands: [{"name", "description", "stdin"}]
//	POST /{name}  runs one: the body is a hostcmd.Call, the answer a hostcmd.Result
//
// The arguments and the input of a call are chosen by whoever drives the
// shell, a language model for instance: a command must treat them as
// untrusted.
package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"sort"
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

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, infos)
	})
	mux.HandleFunc("POST /{name}", func(w http.ResponseWriter, r *http.Request) {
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
