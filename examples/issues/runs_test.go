package issues_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	dive "github.com/loon-rocks/dive-go"
	"github.com/loon-rocks/dive-go/examples/issues"
	"github.com/loon-rocks/dive-go/examples/issues/plans"
	"github.com/loon-rocks/dive-go/token"
)

type fakeDive struct {
	mu       sync.Mutex
	verifier *token.Verifier
	refuse   bool
	runID    string
	atStart  token.RunRecord
	release  chan struct{}
}

func (f *fakeDive) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/plans/file_issue/runs", func(w http.ResponseWriter, r *http.Request) {
		claims, err := f.verifier.Verify(r.Header.Get("Authorization")[len("Bearer "):])
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.runID = claims.ID
		f.atStart = *claims.Record
		refuse := f.refuse
		f.mu.Unlock()
		if refuse {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"code":"shutting_down","message":"stopping"}}`)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"run_id":%q,"session_id":"s1","status":"running","entries_url":"/v1/runs/%s/entries"}`, claims.ID, claims.ID)
	})
	mux.HandleFunc("GET /v1/runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":%q,"session_id":"s1","plan":"file_issue","status":"running","first_seq":1,"cancel_requested":false,"started_at":"2026-12-17T10:00:00Z"}`, r.PathValue("run"))
	})
	mux.HandleFunc("GET /v1/runs/{run}/entries", func(w http.ResponseWriter, r *http.Request) {
		<-f.release
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: entry\nid: 1\ndata: {\"seq\":1,\"run_id\":%q,\"at\":1,\"author\":\"run\",\"kind\":\"run_ended\",\"status\":\"completed\"}\n\n", r.PathValue("run"))
	})
	return mux
}

func newRuns(t *testing.T) (*issues.Runs, *fakeDive) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := token.NewSigner(priv, token.Issuer("https://app.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	records := token.NewMemoryRecords()
	f := &fakeDive{release: make(chan struct{}), verifier: token.NewVerifier(pub, token.Issuer("https://app.example.com")).WithRecords(records)}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return &issues.Runs{Client: dive.NewClient(srv.URL), Signer: signer, Records: records}, f
}

func waitClosed(t *testing.T, records *token.MemoryRecords, runID string) token.RunRecord {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, err := records.Lookup(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Closed() {
			return rec
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the run record was never closed")
	return token.RunRecord{}
}

func TestRunsKeepARecordUntilTheRunEnds(t *testing.T) {
	runs, f := newRuns(t)
	who := issues.Who{Tenant: "acme", User: "ada@example.com", Role: "admin"}
	run, err := runs.Start(context.Background(), who, "support ticket SUP-7", plans.FileIssueInput{Title: "Login fails"})
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != f.runID || f.atStart.Reason != "support ticket SUP-7" || f.atStart.User != "ada@example.com" || f.atStart.Plan != "file_issue" || f.atStart.Closed() {
		t.Fatalf("record when dive serve saw the start: %+v", f.atStart)
	}
	rec, _ := runs.Records.Lookup(context.Background(), run.ID)
	if rec.Closed() {
		t.Fatal("closed while the run is going")
	}
	close(f.release)
	waitClosed(t, runs.Records.(*token.MemoryRecords), run.ID)
}

func TestRunsCloseTheRecordWhenTheStartFails(t *testing.T) {
	runs, f := newRuns(t)
	f.refuse = true
	_, err := runs.Start(context.Background(), issues.Who{Tenant: "acme", User: "ada@example.com"}, "retry", plans.FileIssueInput{Title: "x"})
	if err == nil {
		t.Fatal("the start should fail")
	}
	rec, err := runs.Records.Lookup(context.Background(), f.runID)
	if err != nil || !rec.Closed() {
		t.Fatalf("record %+v %v", rec, err)
	}
	if _, err := runs.Start(context.Background(), issues.Who{Tenant: "acme", User: "ada@example.com"}, " ", plans.FileIssueInput{Title: "x"}); err == nil {
		t.Fatal("a run needs a reason")
	}
}
