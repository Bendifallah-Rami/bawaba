// Command fakemodel is a fake AI provider for local tests.
// It speaks the OpenAI chat format but always answers the same sentence.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	answer    = "Hello! I am a fake model and I always say this."
	wordDelay = 300 * time.Millisecond
)

// chatRequest holds the only fields we need from the request body.
type chatRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Content any `json:"content"` // usually text, but OpenAI also allows a list
	} `json:"messages"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// usage uses the same field names as OpenAI.
type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// countUsage counts one word as one token, so results are easy to check by
// hand. Real models split text into smaller pieces.
func countUsage(req chatRequest) usage {
	in := 0
	for _, m := range req.Messages {
		if text, ok := m.Content.(string); ok {
			in += len(strings.Fields(text))
		}
	}
	out := len(strings.Fields(answer))
	return usage{PromptTokens: in, CompletionTokens: out, TotalTokens: in + out}
}

func main() {
	addr := flag.String("addr", ":9090", "address to listen on")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", handleChat)

	server := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	slog.Info("fake model listening", "addr", *addr)
	if err := server.ListenAndServe(); err != nil {
		slog.Error("fake model stopped", "error", err)
		os.Exit(1)
	}
}

func handleChat(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}

	if req.Stream {
		streamAnswer(w, r, req)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"id":     "fake-1",
		"object": "chat.completion",
		"model":  req.Model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": answer},
			"finish_reason": "stop",
		}},
		"usage": countUsage(req),
	})
}

// streamAnswer sends one word at a time as Server-Sent Events (SSE).
func streamAnswer(w http.ResponseWriter, r *http.Request, req chatRequest) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")

	for _, word := range strings.Fields(answer) {
		// Wait for the next word, or stop early if the caller disconnects.
		select {
		case <-r.Context().Done():
			slog.Info("caller left, I stop generating")
			return
		case <-time.After(wordDelay):
		}

		sendChunk(w, map[string]any{
			"id":     "fake-1",
			"object": "chat.completion.chunk",
			"model":  req.Model,
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]string{"content": word + " "},
			}},
		})
	}

	// Like OpenAI: the counts come last, with no choices, and only on request.
	if req.StreamOptions.IncludeUsage {
		sendChunk(w, map[string]any{
			"id":      "fake-1",
			"object":  "chat.completion.chunk",
			"model":   req.Model,
			"choices": []any{},
			"usage":   countUsage(req),
		})
	}

	fmt.Fprint(w, "data: [DONE]\n\n")
}

// sendChunk writes one SSE event: a "data: " line followed by an empty line.
func sendChunk(w http.ResponseWriter, chunk map[string]any) {
	data, err := json.Marshal(chunk)
	if err != nil {
		slog.Error("cannot encode chunk", "error", err)
		return
	}
	fmt.Fprintf(w, "data: %s\n\n", data)
	http.NewResponseController(w).Flush() // send it now instead of waiting for the buffer to fill
}
