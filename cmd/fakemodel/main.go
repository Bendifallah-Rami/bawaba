// Command fakemodel is a fake AI provider for local tests.
// It speaks the OpenAI chat format but always answers the same sentence.
package main

import (
	"encoding/json"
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
	Model  string `json:"model"`
	Stream bool   `json:"stream"`
}

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", handleChat)

	server := &http.Server{
		Addr:              ":9090",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	slog.Info("fake model listening", "url", "http://localhost:9090")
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
		streamAnswer(w, r, req.Model)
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
	})
}

// streamAnswer sends one word at a time as Server-Sent Events (SSE).
func streamAnswer(w http.ResponseWriter, r *http.Request, model string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	rc := http.NewResponseController(w)

	for _, word := range strings.Fields(answer) {
		// Wait for the next word, or stop early if the caller disconnects.
		select {
		case <-r.Context().Done():
			slog.Info("caller left, I stop generating")
			return
		case <-time.After(wordDelay):
		}

		chunk, err := json.Marshal(map[string]any{
			"id":     "fake-1",
			"object": "chat.completion.chunk",
			"model":  model,
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]string{"content": word + " "},
			}},
		})
		if err != nil {
			slog.Error("cannot encode chunk", "error", err)
			return
		}

		// An SSE event is a "data: " line followed by an empty line.
		fmt.Fprintf(w, "data: %s\n\n", chunk)
		rc.Flush() // send it now instead of waiting for the buffer to fill
	}

	fmt.Fprint(w, "data: [DONE]\n\n")
}
