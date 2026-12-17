// Command fakellm is an OpenAI-compatible chat completions server that
// answers every request with the same reply, for the end-to-end tests'
// dive serve.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
)

const reply = "Order 7 shipped."

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "address to listen on")
	flag.Parse()
	http.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		usage := map[string]int{"prompt_tokens": 10, "completion_tokens": 3, "total_tokens": 13}
		if !body.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": reply}, "finish_reason": "stop"}},
				"usage":   usage,
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunks := []any{
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": reply[:8]}}}},
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": reply[8:]}, "finish_reason": "stop"}}},
			map[string]any{"choices": []any{}, "usage": usage},
		}
		for _, chunk := range chunks {
			data, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	log.Fatal(http.ListenAndServe(*addr, nil))
}
