// Command demo serves the web demo and relays chat completions to an LLM.
//
// The shell and its filesystem run in the browser. This server holds the
// provider credentials: the browser sends the conversation and the tool
// definitions, the server asks the model for the next message, and the browser
// runs the tool calls it gets back.
//
// The server also adds a few commands to the shell of the page, which it runs
// itself: see commands.go.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bornholm/genai/llm"
	"github.com/bornholm/genai/llm/provider"
	_ "github.com/bornholm/genai/llm/provider/all"
	"github.com/bornholm/genai/llm/provider/env"
	"github.com/bornholm/hardness/remote"
	"github.com/joho/godotenv"
)

// maxRequestBytes bounds a chat request, conversation included.
const maxRequestBytes = 8 << 20

func main() {
	addr := flag.String("addr", "127.0.0.1:8787", "listening address")
	webDir := flag.String("web", "../web", "directory of the static files")
	envFile := flag.String("env-file", "../.env", "provider configuration file (GENAI_* variables)")
	withFetch := flag.Bool("fetch", true, "give the shell a fetch command that downloads public URLs from this server")
	hosts := flag.String("hosts", "", "comma-separated host names the demo is reached by, besides localhost (a tunnel, a LAN name)")
	flag.Parse()

	if err := godotenv.Load(*envFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Fatalf("could not read %s: %v", *envFile, err)
	}
	useGatewayShorthand()

	client, err := provider.Create(context.Background(), env.With("GENAI_", *envFile))
	if err != nil {
		// The shell of the demo works without a model, only the chat does not.
		log.Printf("no LLM client, the chat is disabled: %v (see .env.dist)", err)
		client = nil
	}

	mux := http.NewServeMux()
	// The API spends the quota of the provider and fetches URLs: it only
	// answers the pages this server served.
	guard := sameSite(strings.Split(*hosts, ","))
	mux.Handle("POST /api/chat", guard(chatHandler(client)))
	mux.Handle("/api/commands/", guard(http.StripPrefix("/api/commands", remote.NewHandler(remote.Options{
		Commands: demoCommands(*withFetch),
	}))))
	mux.Handle("/", http.FileServer(http.Dir(*webDir)))

	server := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("demo listening on http://%s", *addr)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// sameSite refuses the requests that do not come from a page of this server.
// The Host header must name this machine or one of the allowed hosts, which
// stops a page that points its own domain at 127.0.0.1. When the browser says
// where the request comes from, that must be the same host.
func sameSite(allowed []string) func(http.Handler) http.Handler {
	known := map[string]bool{"localhost": true}
	for _, host := range allowed {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			known[host] = true
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			name := r.Host
			if host, _, err := net.SplitHostPort(r.Host); err == nil {
				name = host
			}
			name = strings.ToLower(name)
			if ip := net.ParseIP(name); !known[name] && (ip == nil || !ip.IsLoopback()) {
				writeError(w, http.StatusForbidden, fmt.Sprintf("host %q is not allowed, start the server with -hosts %s", name, name))
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" {
				if u, err := url.Parse(origin); err != nil || !strings.EqualFold(u.Host, r.Host) {
					writeError(w, http.StatusForbidden, "requests from another site are not allowed")
					return
				}
			} else if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
				writeError(w, http.StatusForbidden, "requests from another site are not allowed")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// defaultGatewayModel is used when API_MODEL is not set.
const defaultGatewayModel = "claude-opus-5-5"

// useGatewayShorthand configures an OpenAI-compatible gateway from API_URL,
// API_KEY and API_MODEL, unless the GENAI_* variables already name a provider.
// It sends the session ID in the x-opencode-session header, which OpenCode Go
// requires and other gateways ignore.
func useGatewayShorthand() {
	url, key := os.Getenv("API_URL"), os.Getenv("API_KEY")
	if os.Getenv("GENAI_CHAT_COMPLETION_PROVIDER") != "" || url == "" || key == "" {
		return
	}
	model := os.Getenv("API_MODEL")
	if model == "" {
		model = defaultGatewayModel
	}
	const prefix = "GENAI_CHAT_COMPLETION_"
	// Setenv only fails on a name or a value it cannot hold, which then
	// shows as a provider that is not configured.
	for name, value := range map[string]string{"PROVIDER": "openai", "OPENAI_BASE_URL": url, "OPENAI_API_KEY": key, "OPENAI_MODEL": model} {
		_ = os.Setenv(prefix+name, value)
	}
	_ = os.Setenv(prefix+"OPENAI_SESSION_HEADER", "x-opencode-session")
	log.Printf("using the gateway of API_URL with model %s", model)
}

// wireMessage is a conversation message as exchanged with the browser.
type wireMessage struct {
	// Role is user, assistant or tool.
	Role    string `json:"role"`
	Content string `json:"content"`
	// ToolCalls, Reasoning and ReasoningDetails belong to assistant messages.
	// The reasoning fields are opaque to the browser, which sends them back
	// unchanged so that reasoning models keep their context between turns.
	ToolCalls        []wireToolCall        `json:"tool_calls,omitempty"`
	Reasoning        string                `json:"reasoning,omitempty"`
	ReasoningDetails []llm.ReasoningDetail `json:"reasoning_details,omitempty"`
	// ToolCallID belongs to tool messages.
	ToolCallID string `json:"tool_call_id,omitempty"`
}

type wireToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Arguments is a JSON object, encoded as a string.
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

type chatRequest struct {
	SessionID string        `json:"session_id"`
	System    string        `json:"system"`
	Messages  []wireMessage `json:"messages"`
	Tools     []wireTool    `json:"tools"`
}

type chatResponse struct {
	Message wireMessage `json:"message"`
	Usage   wireUsage   `json:"usage"`
}

type wireUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

func chatHandler(client llm.ChatCompletionClient) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if client == nil {
			writeError(w, http.StatusServiceUnavailable, "no LLM provider is configured on the server, see .env.dist")
			return
		}
		var req chatRequest
		body := http.MaxBytesReader(w, r.Body, maxRequestBytes)
		if err := json.NewDecoder(body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request: "+err.Error())
			return
		}

		messages := make([]llm.Message, 0, len(req.Messages)+1)
		if req.System != "" {
			messages = append(messages, llm.NewMessage(llm.RoleSystem, req.System))
		}
		for _, m := range req.Messages {
			message, err := toMessage(m)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			messages = append(messages, message)
		}

		opts := []llm.ChatCompletionOptionFunc{llm.WithMessages(messages...)}
		if req.SessionID != "" {
			opts = append(opts, llm.WithSessionID(req.SessionID))
		}
		if len(req.Tools) > 0 {
			tools := make([]llm.Tool, 0, len(req.Tools))
			for _, t := range req.Tools {
				tools = append(tools, llm.NewFuncTool(t.Name, t.Description, t.Parameters, browserOnly))
			}
			opts = append(opts, llm.WithTools(tools...))
		}

		res, err := client.ChatCompletion(r.Context(), opts...)
		if err != nil {
			// The error of the provider can name accounts or URLs: it stays
			// in the log.
			log.Printf("chat completion failed: %v", err)
			writeError(w, http.StatusBadGateway, "the LLM provider did not answer the request, see the log of the server")
			return
		}

		out := chatResponse{
			Message: wireMessage{Role: "assistant", Content: res.Message().Content()},
			Usage: wireUsage{
				PromptTokens:     res.Usage().PromptTokens(),
				CompletionTokens: res.Usage().CompletionTokens(),
			},
		}
		for _, call := range res.ToolCalls() {
			out.Message.ToolCalls = append(out.Message.ToolCalls, wireToolCall{
				ID:        call.ID(),
				Name:      call.Name(),
				Arguments: arguments(call.Parameters()),
			})
		}
		if reasoning, ok := res.(llm.ReasoningChatCompletionResponse); ok {
			out.Message.Reasoning = reasoning.Reasoning()
			out.Message.ReasoningDetails = reasoning.ReasoningDetails()
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(out); err != nil {
			log.Printf("could not write the response: %v", err)
		}
	})
}

func toMessage(m wireMessage) (llm.Message, error) {
	switch m.Role {
	case "user":
		return llm.NewMessage(llm.RoleUser, m.Content), nil
	case "tool":
		return llm.NewToolMessage(m.ToolCallID, llm.NewToolResult(m.Content)), nil
	case "assistant":
		if len(m.ToolCalls) > 0 {
			calls := make([]llm.ToolCall, 0, len(m.ToolCalls))
			for _, c := range m.ToolCalls {
				calls = append(calls, llm.NewToolCall(c.ID, c.Name, c.Arguments))
			}
			return llm.NewReasoningToolCallsMessageWithContent(m.Content, m.Reasoning, m.ReasoningDetails, calls...), nil
		}
		if m.Reasoning != "" || len(m.ReasoningDetails) > 0 {
			return llm.NewAssistantReasoningMessage(m.Content, m.Reasoning, m.ReasoningDetails), nil
		}
		return llm.NewMessage(llm.RoleAssistant, m.Content), nil
	}
	return nil, errors.New("unknown message role: " + m.Role)
}

// arguments returns tool call parameters as a JSON string. Providers hand
// them over either already encoded or as a decoded value.
func arguments(params any) string {
	if s, ok := params.(string); ok {
		return s
	}
	data, err := json.Marshal(params)
	if err != nil {
		return "{}"
	}
	return string(data)
}

// browserOnly is the body of every tool declared to the model: the server
// never runs a tool, the browser does.
func browserOnly(ctx context.Context, params map[string]any) (llm.ToolResult, error) {
	return nil, errors.New("tools run in the browser")
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message}) // the client is gone if this fails
}
