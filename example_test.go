package dive_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"time"

	dive "github.com/loon-rocks/dive-go"
	"github.com/loon-rocks/dive-go/token"
)

func fakeDiveServe() *httptest.Server {
	const run = "28e67bc9-d9e7-4995-ab9e-fbb663d6592b"
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/plans/greet/runs", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"run_id":%q,"session_id":"349d2ec8f590","status":"running","entries_url":"/v1/runs/%s/entries"}`, run, run)
	})
	mux.HandleFunc("GET /v1/runs/{run}/entries", func(w http.ResponseWriter, _ *http.Request) {
		data, err := os.ReadFile("testdata/greet.sse")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("GET /v1/runs/{run}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"session_id":"349d2ec8f590","plan":"greet","status":"completed","outcome":"ok","result":{"greeting":"hello ada"},"first_seq":1,"last_seq":4,"cancel_requested":false,"started_at":"2026-11-13T04:21:25Z","ended_at":"2026-11-13T04:21:26Z"}`, run)
	})
	return httptest.NewServer(mux)
}

func Example() {
	serve := fakeDiveServe()
	defer serve.Close()
	_, appKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		log.Fatal(err)
	}

	signer, err := token.NewSigner(appKey, token.Issuer("https://app.example.com"))
	if err != nil {
		log.Fatal(err)
	}
	start, _, err := signer.Start(token.StartClaims{Plan: "greet", Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		log.Fatal(err)
	}
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	client := dive.NewClient(serve.URL)
	run, err := client.Start(ctx, start, "greet", map[string]any{"name": "ada"})
	if err != nil {
		log.Fatal(err)
	}
	for entry, err := range client.Entries(ctx, read, run.ID) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(entry.Seq, entry.Kind)
	}

	view, err := client.Wait(ctx, read, run.ID)
	if err != nil {
		log.Fatal(err)
	}
	result, err := dive.Result[struct {
		Greeting string `json:"greeting"`
	}](view)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(view.Status, result.Greeting)
	// Output:
	// 1 run_started
	// 2 step_started
	// 3 step_finished
	// 4 run_ended
	// completed hello ada
}

func fakeAskingServe() *httptest.Server {
	var answered atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		if answered.Load() {
			fmt.Fprintf(w, `{"id":%q,"session_id":"9c2e7a1b40d3","plan":"approve","status":"completed","outcome":"ok","result":{"greeting":"hello ada","ok":true},"first_seq":1,"last_seq":7,"cancel_requested":false,"started_at":"2026-12-17T10:00:00Z","ended_at":"2026-12-17T10:00:09Z"}`, r.PathValue("run"))
			return
		}
		fmt.Fprintf(w, `{"id":%q,"session_id":"9c2e7a1b40d3","plan":"approve","status":"suspended","first_seq":1,"cancel_requested":false,"started_at":"2026-12-17T10:00:00Z","question":{"path":"step:approve","prompt":"Greet ada?","schema":{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}},"default":{"ok":false}}}`, r.PathValue("run"))
	})
	mux.HandleFunc("POST /v1/runs/{run}/answers", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		answered.Store(true)
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"id":%q,"session_id":"9c2e7a1b40d3","plan":"approve","status":"queued","first_seq":1,"cancel_requested":false,"started_at":"2026-12-17T10:00:00Z"}`, r.PathValue("run"))
	})
	mux.HandleFunc("GET /v1/runs/{run}/entries", func(w http.ResponseWriter, r *http.Request) {
		run := r.PathValue("run")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "id: 1\nevent: entry\ndata: {\"seq\":1,\"run_id\":%q,\"at\":1,\"author\":\"run\",\"kind\":\"run_started\"}\n\n", run)
		fmt.Fprintf(w, "id: 2\nevent: entry\ndata: {\"seq\":2,\"run_id\":%q,\"path\":\"step:approve\",\"at\":2,\"author\":\"run\",\"kind\":\"ask\"}\n\n", run)
		fmt.Fprint(w, "event: suspended\ndata: {\"path\":\"step:approve\",\"prompt\":\"Greet ada?\",\"schema\":{\"type\":\"object\"},\"default\":{\"ok\":false}}\n\n")
		w.(http.Flusher).Flush()
		for !answered.Load() {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		fmt.Fprintf(w, "id: 3\nevent: entry\ndata: {\"seq\":3,\"run_id\":%q,\"path\":\"step:approve\",\"at\":3,\"author\":\"ada@example.com\",\"kind\":\"answer\"}\n\n", run)
		fmt.Fprintf(w, "id: 4\nevent: entry\ndata: {\"seq\":4,\"run_id\":%q,\"at\":4,\"author\":\"run\",\"kind\":\"run_ended\"}\n\n", run)
	})
	return httptest.NewServer(mux)
}

func ExampleWithSuspended() {
	serve := fakeAskingServe()
	defer serve.Close()
	_, appKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	signer, err := token.NewSigner(appKey, token.Issuer("https://app.example.com"))
	if err != nil {
		log.Fatal(err)
	}
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	client := dive.NewClient(serve.URL)
	const runID = "5b1f0d7e-3c55-4c43-9d0a-6a3f2f9b7c10"
	answerIt := dive.WithSuspended(func(q dive.Question) {
		fmt.Println("asked:", q.Path, q.Prompt)
		answer, err := signer.Answer(token.AnswerClaims{RunID: runID, Plan: "approve", Tenant: "acme", User: "ada@example.com"})
		if err != nil {
			log.Fatal(err)
		}
		if _, err := client.Answer(ctx, answer, runID, q.Path, map[string]bool{"ok": true}); err != nil && !errors.Is(err, dive.ErrNotAsking) {
			log.Fatal(err)
		}
	})
	for entry, err := range client.Entries(ctx, read, runID, answerIt) {
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(entry.Seq, entry.Kind)
	}
	// Output:
	// 1 run_started
	// 2 ask
	// asked: step:approve Greet ada?
	// 3 answer
	// 4 run_ended
}

func ExampleClient_Answer() {
	serve := fakeAskingServe()
	defer serve.Close()
	_, appKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	signer, err := token.NewSigner(appKey, token.Issuer("https://app.example.com"))
	if err != nil {
		log.Fatal(err)
	}
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	client := dive.NewClient(serve.URL)
	const runID = "5b1f0d7e-3c55-4c43-9d0a-6a3f2f9b7c10"
	view, err := client.Wait(ctx, read, runID)
	if err != nil {
		log.Fatal(err)
	}
	for view.Status == dive.StatusSuspended {
		q := view.Question
		fmt.Println(q.Path, q.Prompt)

		answer, err := signer.Answer(token.AnswerClaims{RunID: view.ID, Plan: view.Plan, Tenant: "acme", User: "ada@example.com"})
		if err != nil {
			log.Fatal(err)
		}
		queued, err := client.Answer(ctx, answer, view.ID, q.Path, map[string]bool{"ok": true})
		if errors.Is(err, dive.ErrNotAsking) {
			queued, err = client.Run(ctx, read, view.ID)
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(queued.Status)

		if view, err = client.Wait(ctx, read, view.ID); err != nil {
			log.Fatal(err)
		}
	}
	result, err := dive.Result[struct {
		Greeting string `json:"greeting"`
		OK       bool   `json:"ok"`
	}](view)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(view.Status, result.Greeting, result.OK)
	// Output:
	// step:approve Greet ada?
	// queued
	// completed hello ada true
}
