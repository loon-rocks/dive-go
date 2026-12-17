package dive_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	dive "github.com/loon-rocks/dive-go"
)

const askRun = "5b1f0d7e-3c55-4c43-9d0a-6a3f2f9b7c10"

type lifecycle struct {
	mu        sync.Mutex
	statuses  []string
	reads     int
	conns     int
	entries   []string
	hold      bool
	streamed  bool
	closed    chan struct{}
	answers   []map[string]any
	answerTok []string
}

func runJSON(status string) string {
	question := ""
	result := "null"
	ended := "null"
	if status == "suspended" {
		question = `,"question":{"path":"step:approve","prompt":"File ENG-142 as urgent?","schema":{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"}}},"default":{"ok":false}}`
	}
	if status == "completed" {
		result = `{"ok":true}`
		ended = `"2026-12-17T10:00:05Z"`
	}
	return fmt.Sprintf(`{"id":%q,"session_id":"9c2e7a1b40d3","plan":"approve","status":%q,"outcome":null,"result":%s,"error":null,"first_seq":1,"last_seq":null,"cancel_requested":false,"usage":null,"started_at":"2026-12-17T10:00:00Z","ended_at":%s%s}`, askRun, status, result, ended, question)
}

func entryEvent(seq int, kind, path string) string {
	p := ""
	if path != "" {
		p = fmt.Sprintf(`,"path":%q`, path)
	}
	return fmt.Sprintf("event: entry\nid: %d\ndata: {\"seq\":%d,\"run_id\":%q,\"at\":1,\"author\":\"run\",\"kind\":%q%s}\n\n", seq, seq, askRun, kind, p)
}

const suspendedEvent = "event: suspended\ndata: {\"path\":\"step:approve\",\"prompt\":\"File ENG-142 as urgent?\",\"schema\":{\"type\":\"object\"},\"default\":{\"ok\":false}}\n\n"

func newLifecycle(t *testing.T, statuses []string, kinds ...string) (*lifecycle, *dive.Client) {
	t.Helper()
	l := &lifecycle{statuses: statuses, closed: make(chan struct{}, 8)}
	seq := 0
	for _, kind := range kinds {
		if kind == "suspended" {
			l.entries = append(l.entries, suspendedEvent)
			continue
		}
		path := ""
		if kind == "ask" || kind == "answer" {
			path = "step:approve"
		}
		seq++
		l.entries = append(l.entries, entryEvent(seq, kind, path))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/runs/{run}", func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		status := l.statuses[min(l.reads, len(l.statuses)-1)]
		if l.streamed && !l.hold {
			status = l.statuses[len(l.statuses)-1]
		}
		l.reads++
		l.mu.Unlock()
		io.WriteString(w, runJSON(status))
	})
	mux.HandleFunc("GET /v1/runs/{run}/entries", func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.conns++
		hold := l.hold
		l.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, e := range l.entries {
			io.WriteString(w, e)
		}
		w.(http.Flusher).Flush()
		l.mu.Lock()
		l.streamed = true
		l.mu.Unlock()
		if hold {
			for {
				select {
				case <-r.Context().Done():
					l.closed <- struct{}{}
					return
				case <-time.After(20 * time.Millisecond):
					io.WriteString(w, ": heartbeat\n\n")
					w.(http.Flusher).Flush()
				}
			}
		}
	})
	mux.HandleFunc("POST /v1/runs/{run}/answers", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		l.mu.Lock()
		l.answers = append(l.answers, body)
		l.answerTok = append(l.answerTok, r.Header.Get("Authorization"))
		l.mu.Unlock()
		if r.PathValue("run") != askRun {
			writeAPIError(w, 404, "not_found", "no run", nil)
			return
		}
		switch {
		case body["path"] != "step:approve":
			writeAPIError(w, 409, "not_asking", "run is waiting for an answer at step:approve, not this one", nil)
		case strings.HasPrefix(r.Header.Get("Authorization"), "Bearer other"):
			writeAPIError(w, 403, "forbidden", "only the user who started a run can answer it", nil)
		case strings.HasPrefix(r.Header.Get("Authorization"), "Bearer used"):
			writeAPIError(w, 409, "idempotency_violation", "the token's jti already brought an answer to this run", nil)
		default:
			answer, _ := body["answer"].(map[string]any)
			if _, ok := answer["ok"].(bool); !ok {
				writeAPIError(w, 422, "invalid_input", "the answer doesn't match the question's schema", map[string]any{"problems": []string{"/ok: expected boolean"}})
				return
			}
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, runJSON("queued"))
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return l, dive.NewClient(srv.URL)
}

func TestRunDecodesTheQuestionOfASuspendedRun(t *testing.T) {
	_, c := newLifecycle(t, []string{"suspended"})
	view, err := c.Run(context.Background(), fakeToken, askRun)
	if err != nil {
		t.Fatal(err)
	}
	q := view.Question
	if view.Status != dive.StatusSuspended || q == nil || q.Path != "step:approve" || q.Prompt != "File ENG-142 as urgent?" {
		t.Fatalf("view %+v question %+v", view, q)
	}
	if !strings.Contains(string(q.Schema), `"required":["ok"]`) || string(q.Default) != `{"ok":false}` {
		t.Fatalf("schema %s default %s", q.Schema, q.Default)
	}
	_, err = dive.Result[map[string]bool](view)
	if !errors.Is(err, dive.ErrSuspended) || !strings.Contains(err.Error(), "step:approve") {
		t.Fatalf("result of a suspended run: %v", err)
	}
}

func TestRunHasNoQuestionUnlessSuspended(t *testing.T) {
	_, c := newLifecycle(t, []string{"queued"})
	view, err := c.Run(context.Background(), fakeToken, askRun)
	if err != nil || view.Status != dive.StatusQueued || view.Question != nil {
		t.Fatalf("view %+v %v", view, err)
	}
	if _, err := dive.Result[map[string]bool](view); err == nil || errors.Is(err, dive.ErrSuspended) {
		t.Fatalf("result of a queued run: %v", err)
	}
}

func TestAnswerSendsThePathAndAnswer(t *testing.T) {
	l, c := newLifecycle(t, []string{"suspended"})
	view, err := c.Answer(context.Background(), "fresh.answer.token", askRun, "step:approve", map[string]bool{"ok": true})
	if err != nil {
		t.Fatal(err)
	}
	if view.Status != dive.StatusQueued || view.Question != nil {
		t.Fatalf("view %+v", view)
	}
	body, _ := json.Marshal(l.answers[0])
	if string(body) != `{"answer":{"ok":true},"path":"step:approve"}` || l.answerTok[0] != "Bearer fresh.answer.token" {
		t.Fatalf("body %s auth %q", body, l.answerTok[0])
	}
}

func TestAnswerErrors(t *testing.T) {
	l, c := newLifecycle(t, []string{"suspended"})
	ctx := context.Background()
	var api *dive.APIError

	_, err := c.Answer(ctx, "fresh", askRun, "step:other", map[string]bool{"ok": true})
	if !errors.Is(err, dive.ErrNotAsking) || !errors.As(err, &api) || api.Code != dive.CodeNotAsking || api.Status != 409 {
		t.Fatalf("other path: %v", err)
	}
	if errors.Is(err, dive.ErrIdempotencyViolation) {
		t.Fatal("not_asking isn't an idempotency violation")
	}

	if errors.Is(err, dive.ErrAnswerTokenUsed) {
		t.Fatal("not_asking isn't a used answer token")
	}

	_, err = c.Answer(ctx, "used.answer.token", askRun, "step:approve", map[string]bool{"ok": true})
	if !errors.Is(err, dive.ErrAnswerTokenUsed) || !errors.As(err, &api) || api.Code != dive.CodeIdempotencyViolation || api.Status != 409 {
		t.Fatalf("used token: %v", err)
	}
	if errors.Is(err, dive.ErrNotAsking) || errors.Is(err, dive.ErrIdempotencyViolation) {
		t.Fatalf("a used answer token is neither not_asking nor a start's violation: %v", err)
	}

	_, err = c.Answer(ctx, "fresh", askRun, "step:approve", map[string]string{"ok": "yes"})
	if !errors.As(err, &api) || api.Code != dive.CodeInvalidInput || len(api.Problems) != 1 || errors.Is(err, dive.ErrNotAsking) {
		t.Fatalf("bad answer: %v", err)
	}

	_, err = c.Answer(ctx, "other.user.token", askRun, "step:approve", map[string]bool{"ok": true})
	if !errors.As(err, &api) || api.Code != dive.CodeForbidden {
		t.Fatalf("other user: %v", err)
	}

	_, err = c.Answer(ctx, "fresh", "missing", "step:approve", map[string]bool{"ok": true})
	if !errors.As(err, &api) || api.Code != dive.CodeNotFound {
		t.Fatalf("unknown run: %v", err)
	}

	sent := len(l.answers)
	if _, err := c.Answer(ctx, "fresh", askRun, "step:approve", nil); err == nil || len(l.answers) != sent {
		t.Fatalf("a nil answer must fail without a request: %v", err)
	}
}

func TestWaitReturnsASuspendedRunAtOnce(t *testing.T) {
	l, c := newLifecycle(t, []string{"suspended"})
	view, err := c.Wait(context.Background(), fakeToken, askRun)
	if err != nil || view.Status != dive.StatusSuspended || view.Question == nil {
		t.Fatalf("view %+v %v", view, err)
	}
	if l.conns != 0 {
		t.Fatalf("a suspended run needs no stream, got %d", l.conns)
	}
}

func TestWaitStopsWhenAnAskSuspendsTheRun(t *testing.T) {
	l, c := newLifecycle(t, []string{"running", "suspended"}, "run_started", "step_started", "checkpoint", "ask", "suspended")
	l.hold = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	view, err := c.Wait(ctx, fakeToken, askRun)
	if err != nil {
		t.Fatal(err)
	}
	if view.Status != dive.StatusSuspended || view.Question == nil || view.Question.Path != "step:approve" {
		t.Fatalf("view %+v", view)
	}
	select {
	case <-l.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait left the entry stream open")
	}
	if l.reads != 2 {
		t.Fatalf("reads %d, want the first read and one after the suspended event", l.reads)
	}
}

func TestWaitPassesTheQuestionToWithSuspended(t *testing.T) {
	l, c := newLifecycle(t, []string{"running", "suspended"}, "run_started", "ask", "suspended")
	l.hold = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var got []dive.Question
	view, err := c.Wait(ctx, fakeToken, askRun, dive.WithSuspended(func(q dive.Question) { got = append(got, q) }))
	if err != nil || view.Status != dive.StatusSuspended {
		t.Fatalf("view %+v %v", view, err)
	}
	if len(got) != 1 || got[0].Path != "step:approve" {
		t.Fatalf("questions %+v", got)
	}
}

func TestEntriesSendsTheQuestionAndCarriesOnAfterTheAnswer(t *testing.T) {
	l, c := newLifecycle(t, []string{"completed"}, "run_started", "ask", "suspended", "answer", "run_resumed", "run_ended")
	ctx := context.Background()
	var kinds []string
	var questions []dive.Question
	answered := 0
	onSuspended := dive.WithSuspended(func(q dive.Question) {
		questions = append(questions, q)
		if _, err := c.Answer(ctx, "fresh", askRun, q.Path, map[string]bool{"ok": true}); err != nil {
			t.Error(err)
			return
		}
		answered++
	})
	for entry, err := range c.Entries(ctx, fakeToken, askRun, onSuspended) {
		if err != nil {
			t.Fatal(err)
		}
		if entry.Seq == 0 {
			t.Fatalf("a suspended event came through as entry %+v", entry)
		}
		kinds = append(kinds, entry.Kind)
	}
	want := []string{"run_started", dive.KindAsk, dive.KindAnswer, dive.KindRunResumed, dive.KindRunEnded}
	if strings.Join(kinds, " ") != strings.Join(want, " ") {
		t.Fatalf("kinds %v", kinds)
	}
	if len(questions) != 1 || answered != 1 || len(l.answers) != 1 {
		t.Fatalf("questions %+v answered %d answers %v", questions, answered, l.answers)
	}
	q := questions[0]
	if q.Path != "step:approve" || q.Prompt != "File ENG-142 as urgent?" || string(q.Schema) != `{"type":"object"}` || string(q.Default) != `{"ok":false}` {
		t.Fatalf("question %+v", q)
	}
}

func TestEntriesDropsSuspendedEventsWithoutWithSuspended(t *testing.T) {
	_, c := newLifecycle(t, []string{"completed"}, "run_started", "ask", "suspended", "answer", "run_ended")
	var kinds []string
	for entry, err := range c.Entries(context.Background(), fakeToken, askRun) {
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, entry.Kind)
	}
	if strings.Join(kinds, " ") != "run_started ask answer run_ended" {
		t.Fatalf("kinds %v", kinds)
	}
}

func TestEntriesFailsOnAMalformedQuestion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, entryEvent(1, "ask", "step:approve"))
		io.WriteString(w, "event: suspended\ndata: {not json\n\n")
	}))
	t.Cleanup(srv.Close)
	c := dive.NewClient(srv.URL)
	var last error
	for _, err := range c.Entries(context.Background(), fakeToken, askRun, dive.WithSuspended(func(dive.Question) {})) {
		last = err
	}
	if last == nil || !strings.Contains(last.Error(), "question") {
		t.Fatalf("err %v", last)
	}
}

func TestWaitKeepsGoingThroughQueued(t *testing.T) {
	l, c := newLifecycle(t, []string{"queued", "completed"}, "run_started", "checkpoint", "run_requeued", "run_resumed", "run_ended")
	view, err := c.Wait(context.Background(), fakeToken, askRun)
	if err != nil || view.Status != dive.StatusCompleted || l.conns != 1 {
		t.Fatalf("view %+v %v conns %d", view, err, l.conns)
	}
}

func TestWaitKeepsGoingWhenTheAskIsAnsweredBeforeItLooks(t *testing.T) {
	l, c := newLifecycle(t, []string{"running", "queued", "completed"}, "run_started", "ask", "answer", "run_resumed", "step_finished", "run_ended")
	view, err := c.Wait(context.Background(), fakeToken, askRun)
	if err != nil || view.Status != dive.StatusCompleted {
		t.Fatalf("view %+v %v", view, err)
	}
	result, err := dive.Result[map[string]bool](view)
	if err != nil || !result["ok"] || l.conns != 1 {
		t.Fatalf("result %v %v conns %d", result, err, l.conns)
	}
}

func TestEntriesNamesTheLifecycleKinds(t *testing.T) {
	_, c := newLifecycle(t, []string{"completed"}, "run_started", "ask", "answer", "run_resumed", "checkpoint", "run_requeued", "run_ended")
	var kinds []string
	var paths []string
	for entry, err := range c.Entries(context.Background(), fakeToken, askRun) {
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, entry.Kind)
		paths = append(paths, entry.Path)
	}
	want := []string{"run_started", dive.KindAsk, dive.KindAnswer, dive.KindRunResumed, dive.KindCheckpoint, dive.KindRunRequeued, dive.KindRunEnded}
	if strings.Join(kinds, " ") != strings.Join(want, " ") || paths[1] != "step:approve" {
		t.Fatalf("kinds %v paths %v", kinds, paths)
	}
}
