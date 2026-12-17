package dive_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dive "github.com/loon-rocks/dive-go"
	"github.com/loon-rocks/dive-go/token"
)

func droppingProxy(t *testing.T, upstream string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	var dropped atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/entries") || !dropped.CompareAndSwap(0, 1) {
			proxy.ServeHTTP(w, r)
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, upstream+r.URL.Path, nil)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		reader := bufio.NewReader(resp.Body)
		for {
			line, err := reader.ReadString('\n')
			_, _ = io.WriteString(w, line)
			if err != nil || line == "\n" {
				break
			}
		}
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(srv.Close)
	return srv, &dropped
}

func TestAgainstDiveServe(t *testing.T) {
	upstream := os.Getenv("DIVE_E2E_URL")
	if upstream == "" {
		t.Skip("set DIVE_E2E_URL to a dive serve --dev-key with a greet plan, and DIVE_DEV_KEY to its key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	signer, err := token.DevSigner()
	if err != nil {
		t.Fatal(err)
	}
	proxy, dropped := droppingProxy(t, upstream)
	client := dive.NewClient(proxy.URL)
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	plans, err := client.Plans(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) == 0 {
		t.Fatal("no plans")
	}
	start, runID, err := signer.Start(token.StartClaims{Plan: "greet", Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := client.Start(ctx, start, "greet", map[string]string{"name": "ada"})
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != runID {
		t.Fatalf("run id %s, want the token's jti %s", run.ID, runID)
	}
	var seqs []uint64
	var last string
	for entry, err := range client.Entries(ctx, read, run.ID, dive.ReconnectDelay(10*time.Millisecond)) {
		if err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, entry.Seq)
		last = entry.Kind
	}
	if dropped.Load() != 1 {
		t.Fatal("the proxy didn't drop the first stream")
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			t.Fatalf("seqs %v skip or repeat", seqs)
		}
	}
	if len(seqs) < 4 || last != dive.KindRunEnded {
		t.Fatalf("seqs %v, last kind %s", seqs, last)
	}
	view, err := client.Wait(ctx, read, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	result, err := dive.Result[struct {
		Greeting string `json:"greeting"`
	}](view)
	if err != nil || result.Greeting != "hello ada" {
		t.Fatalf("result %+v %v", result, err)
	}
	_, err = client.Start(ctx, start, "greet", map[string]string{"name": "ada"})
	var already *dive.AlreadyStartedError
	if !errors.As(err, &already) || already.Run.ID != run.ID {
		t.Fatalf("repeat start: %v", err)
	}
	cancelled, err := client.Cancel(ctx, read, run.ID)
	if err != nil || cancelled.Status != dive.StatusCompleted {
		t.Fatalf("cancel a finished run: %+v %v", cancelled, err)
	}
	_, err = client.Start(ctx, start, "greet", map[string]string{})
	if err == nil {
		t.Fatal("a reused token must not start a second run")
	}
	bad, _, _ := signer.Start(token.StartClaims{Plan: "greet", Tenant: "acme", User: "ada@example.com"})
	_, err = client.Start(ctx, bad, "greet", map[string]string{})
	var api *dive.APIError
	if !errors.As(err, &api) || api.Code != dive.CodeInvalidInput {
		t.Fatalf("missing input: %v", err)
	}
	_, err = client.Run(ctx, read, "no-such-run")
	if !errors.As(err, &api) || api.Code != dive.CodeNotFound {
		t.Fatalf("unknown run: %v", err)
	}
}

func TestAnswerAgainstDiveServe(t *testing.T) {
	upstream := os.Getenv("DIVE_E2E_URL")
	if upstream == "" {
		t.Skip("set DIVE_E2E_URL to a dive serve --dev-key with an approve plan, and DIVE_DEV_KEY to its key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	signer, err := token.DevSigner()
	if err != nil {
		t.Fatal(err)
	}
	client := dive.NewClient(upstream)
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Plan(ctx, read, "approve"); err != nil {
		t.Skipf("no approve plan, so this dive serve predates answers (run mise run e2e with DIVE_BIN set to a dive built from main): %v", err)
	}
	start, _, err := signer.Start(token.StartClaims{Plan: "approve", Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := client.Start(ctx, start, "approve", map[string]string{"name": "ada"})
	if err != nil {
		t.Fatal(err)
	}
	view, err := client.Wait(ctx, read, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Status != dive.StatusSuspended || view.Question == nil || view.Question.Path != "step:approve" || view.Question.Prompt != "Greet ada?" {
		t.Fatalf("view %+v question %+v", view, view.Question)
	}
	if _, err := dive.Result[map[string]any](view); !errors.Is(err, dive.ErrSuspended) {
		t.Fatalf("result of a suspended run: %v", err)
	}
	var api *dive.APIError
	_, err = client.Answer(ctx, start, run.ID, view.Question.Path, map[string]bool{"ok": true})
	if !errors.Is(err, dive.ErrAnswerTokenUsed) {
		t.Fatalf("an answer with the run's start token: %v", err)
	}
	otherPlan, err := signer.Answer(token.AnswerClaims{RunID: run.ID, Plan: "greet", Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Answer(ctx, otherPlan, run.ID, view.Question.Path, map[string]bool{"ok": true})
	if !errors.As(err, &api) || api.Code != dive.CodeForbidden {
		t.Fatalf("an answer for another plan: %v", err)
	}
	bob, err := signer.Answer(token.AnswerClaims{RunID: run.ID, Plan: view.Plan, Tenant: "acme", User: "bob@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Answer(ctx, bob, run.ID, view.Question.Path, map[string]bool{"ok": true})
	if !errors.As(err, &api) || api.Code != dive.CodeForbidden {
		t.Fatalf("an answer from another user: %v", err)
	}
	fresh, err := signer.Answer(token.AnswerClaims{RunID: run.ID, Plan: view.Plan, Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Answer(ctx, fresh, run.ID, view.Question.Path, map[string]string{"ok": "yes"})
	if !errors.As(err, &api) || api.Code != dive.CodeInvalidInput || len(api.Problems) == 0 {
		t.Fatalf("an answer that doesn't match the schema: %v", err)
	}
	_, err = client.Answer(ctx, fresh, run.ID, "step:other", map[string]bool{"ok": true})
	if !errors.Is(err, dive.ErrNotAsking) {
		t.Fatalf("an answer at another path: %v", err)
	}
	answered, err := client.Answer(ctx, fresh, run.ID, view.Question.Path, map[string]bool{"ok": true})
	if err != nil {
		t.Fatal(err)
	}
	if answered.Status == dive.StatusSuspended || answered.Question != nil {
		t.Fatalf("answered %+v", answered)
	}
	_, err = client.Answer(ctx, fresh, run.ID, view.Question.Path, map[string]bool{"ok": true})
	if !errors.Is(err, dive.ErrAnswerTokenUsed) {
		t.Fatalf("a replayed answer: %v", err)
	}
	second, err := signer.Answer(token.AnswerClaims{RunID: run.ID, Plan: view.Plan, Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Answer(ctx, second, run.ID, view.Question.Path, map[string]bool{"ok": true})
	if !errors.Is(err, dive.ErrNotAsking) {
		t.Fatalf("a second answer: %v", err)
	}
	done, err := client.Wait(ctx, read, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	result, err := dive.Result[struct {
		Greeting string `json:"greeting"`
		OK       bool   `json:"ok"`
	}](done)
	if err != nil || result.Greeting != "hello ada" || !result.OK {
		t.Fatalf("result %+v %v (status %s, error %q)", result, err, done.Status, done.Error)
	}
	var kinds []string
	for entry, err := range client.Entries(ctx, read, run.ID) {
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, entry.Kind)
	}
	joined := strings.Join(kinds, " ")
	if !strings.Contains(joined, dive.KindAsk+" "+dive.KindAnswer+" "+dive.KindRunResumed) {
		t.Fatalf("kinds %v", kinds)
	}
}

func TestSuspendedEventAgainstDiveServe(t *testing.T) {
	upstream := os.Getenv("DIVE_E2E_URL")
	if upstream == "" {
		t.Skip("set DIVE_E2E_URL to a dive serve --dev-key with an approve plan, and DIVE_DEV_KEY to its key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	signer, err := token.DevSigner()
	if err != nil {
		t.Fatal(err)
	}
	client := dive.NewClient(upstream)
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Plan(ctx, read, "approve"); err != nil {
		t.Skipf("no approve plan, so this dive serve predates answers (run mise run e2e with DIVE_BIN set to a dive built from main): %v", err)
	}
	start, _, err := signer.Start(token.StartClaims{Plan: "approve", Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := client.Start(ctx, start, "approve", map[string]string{"name": "bea"})
	if err != nil {
		t.Fatal(err)
	}
	var questions []dive.Question
	onSuspended := dive.WithSuspended(func(q dive.Question) {
		questions = append(questions, q)
		answer, err := signer.Answer(token.AnswerClaims{RunID: run.ID, Plan: "approve", Tenant: "acme", User: "ada@example.com"})
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := client.Answer(ctx, answer, run.ID, q.Path, map[string]bool{"ok": true}); err != nil {
			t.Error(err)
		}
	})
	var kinds []string
	for entry, err := range client.Entries(ctx, read, run.ID, onSuspended) {
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, entry.Kind)
	}
	if len(questions) != 1 || questions[0].Path != "step:approve" || questions[0].Prompt != "Greet bea?" || string(questions[0].Default) != `{"ok":false}` {
		t.Fatalf("questions %+v", questions)
	}
	joined := strings.Join(kinds, " ")
	if !strings.Contains(joined, dive.KindAsk+" "+dive.KindAnswer) || kinds[len(kinds)-1] != dive.KindRunEnded {
		t.Fatalf("kinds %v", kinds)
	}
	view, err := client.Run(ctx, read, run.ID)
	if err != nil || view.Status != dive.StatusCompleted {
		t.Fatalf("view %+v %v", view, err)
	}
}

func postJSON(t *testing.T, ctx context.Context, url string, tok token.Token, body any) (int, map[string]any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+string(tok))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestChatTurnAgainstDiveServe(t *testing.T) {
	upstream := os.Getenv("DIVE_E2E_URL")
	if upstream == "" || os.Getenv("DIVE_E2E_CHAT") == "" {
		t.Skip("set DIVE_E2E_URL to a dive serve --dev-key with a support agent on a fake model, DIVE_DEV_KEY to its key, and DIVE_E2E_CHAT=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	signer, err := token.DevSigner()
	if err != nil {
		t.Fatal(err)
	}
	client := dive.NewClient(upstream)
	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com", Scopes: token.ChatScopes})
	if err != nil {
		t.Fatal(err)
	}
	status, conv := postJSON(t, ctx, upstream+"/v1/conversations", read, map[string]any{})
	session, _ := conv["id"].(string)
	if status != http.StatusOK || session == "" {
		t.Fatalf("conversation %d %v", status, conv)
	}
	turn, turnID, err := signer.Turn(token.TurnClaims{Session: session, Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	status, resp := postJSON(t, ctx, upstream+"/v1/responses", turn, map[string]any{"model": "support", "conversation": session, "input": "Where is order 7?"})
	if status != http.StatusOK || resp["id"] != turnID || resp["status"] != "completed" {
		t.Fatalf("response %d %v", status, resp)
	}
	view, err := client.Wait(ctx, read, turnID)
	if err != nil || view.Status != dive.StatusCompleted || view.SessionID != session {
		t.Fatalf("turn run %+v %v", view, err)
	}
	var kinds []string
	for entry, err := range client.Entries(ctx, read, turnID) {
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, entry.Kind)
	}
	if len(kinds) < 3 || kinds[0] != "run_started" || kinds[len(kinds)-1] != dive.KindRunEnded || !strings.Contains(strings.Join(kinds, " "), "message") {
		t.Fatalf("kinds %v", kinds)
	}
	status, resp = postJSON(t, ctx, upstream+"/v1/responses", turn, map[string]any{"model": "support", "conversation": session, "input": "Again?"})
	if status != http.StatusConflict {
		t.Fatalf("a reused turn token: %d %v", status, resp)
	}
	other, _, err := signer.Turn(token.TurnClaims{Session: "another-conversation", Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	status, resp = postJSON(t, ctx, upstream+"/v1/responses", other, map[string]any{"model": "support", "conversation": session, "input": "Hi"})
	if status != http.StatusForbidden {
		t.Fatalf("a turn token for another conversation: %d %v", status, resp)
	}
}
