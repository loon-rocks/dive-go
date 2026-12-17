package token_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"sync"
	"testing"

	"github.com/loon-rocks/dive-go/token"
)

func TestMemoryRecordsOpenLookupClose(t *testing.T) {
	ctx := context.Background()
	records := token.NewMemoryRecords()
	data := map[string]any{"ticket": "SUP-7"}
	rec := token.RunRecord{RunID: "run-1", Tenant: "acme", User: "ada@example.com", Plan: "file_issue", Reason: "support form", Data: data}
	if err := records.Open(ctx, rec); err != nil {
		t.Fatal(err)
	}
	data["ticket"] = "changed"
	if err := records.Open(ctx, rec); !errors.Is(err, token.ErrRecordExists) {
		t.Fatalf("second open: %v", err)
	}
	if err := records.Open(ctx, token.RunRecord{}); err == nil {
		t.Fatal("a record without a RunID must fail")
	}
	got, err := records.Lookup(ctx, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Reason != "support form" || got.User != "ada@example.com" || got.OpenedAt.IsZero() || got.Closed() || got.Data["ticket"] != "SUP-7" {
		t.Fatalf("record %+v", got)
	}
	got.Data["ticket"] = "mutated"
	if again, _ := records.Lookup(ctx, "run-1"); again.Data["ticket"] != "SUP-7" {
		t.Fatal("Lookup must return a copy")
	}
	if err := records.Close(ctx, "run-1"); err != nil {
		t.Fatal(err)
	}
	closed, _ := records.Lookup(ctx, "run-1")
	if !closed.Closed() {
		t.Fatal("not closed")
	}
	if err := records.Close(ctx, "run-1"); err != nil {
		t.Fatal(err)
	}
	if again, _ := records.Lookup(ctx, "run-1"); !again.ClosedAt.Equal(closed.ClosedAt) {
		t.Fatal("a second Close moved ClosedAt")
	}
	if _, err := records.Lookup(ctx, "nope"); !errors.Is(err, token.ErrNoRecord) {
		t.Fatalf("lookup: %v", err)
	}
	if err := records.Close(ctx, "nope"); !errors.Is(err, token.ErrNoRecord) {
		t.Fatalf("close: %v", err)
	}
}

func TestMemoryRecordsConcurrent(t *testing.T) {
	ctx := context.Background()
	records := token.NewMemoryRecords()
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := string(rune('a' + i%26))
			_ = records.Open(ctx, token.RunRecord{RunID: id})
			_, _ = records.Lookup(ctx, id)
			_ = records.Close(ctx, id)
		}()
	}
	wg.Wait()
}

type failingRecords struct{ token.RunRecords }

func (failingRecords) Lookup(context.Context, string) (token.RunRecord, error) {
	return token.RunRecord{}, errors.New("connection refused")
}

func TestVerifierWithRecords(t *testing.T) {
	ctx := context.Background()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := token.NewSigner(priv, token.Issuer("https://app.example.com"))
	if err != nil {
		t.Fatal(err)
	}
	records := token.NewMemoryRecords()
	plain := token.NewVerifier(pub, token.Issuer("https://app.example.com"))
	v := plain.WithRecords(records)

	start, runID, err := signer.Start(token.StartClaims{Plan: "file_issue", Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = v.VerifyContext(ctx, string(start))
	if !errors.Is(err, token.ErrInvalidToken) || !errors.Is(err, token.ErrNoRecord) {
		t.Fatalf("no record: %v", err)
	}
	if _, err := plain.Verify(string(start)); err != nil {
		t.Fatalf("WithRecords changed the receiver: %v", err)
	}

	if err := records.Open(ctx, token.RunRecord{RunID: runID, Tenant: "acme", User: "ada@example.com", Plan: "file_issue", Reason: "support form"}); err != nil {
		t.Fatal(err)
	}
	claims, err := v.Verify(string(start))
	if err != nil {
		t.Fatal(err)
	}
	if claims.Record == nil || claims.Record.RunID != runID || claims.Record.Reason != "support form" {
		t.Fatalf("record %+v", claims.Record)
	}
	if plainClaims, _ := plain.Verify(string(start)); plainClaims.Record != nil {
		t.Fatal("a Verifier without records sets no Record")
	}

	answer, err := signer.Answer(token.AnswerClaims{RunID: runID, Plan: "file_issue", Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	answered, err := v.VerifyContext(ctx, string(answer))
	if err != nil {
		t.Fatalf("an answer token finds its run's record: %v", err)
	}
	if answered.Record == nil || answered.Record.RunID != runID || answered.RunID != runID || answered.ID == runID {
		t.Fatalf("answer claims %+v record %+v", answered, answered.Record)
	}

	read, err := signer.Reader(token.ReadClaims{Tenant: "acme", User: "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if claims, err := v.Verify(string(read)); err != nil || claims.Record != nil {
		t.Fatalf("a read token isn't checked: %+v %v", claims, err)
	}

	if err := records.Close(ctx, runID); err != nil {
		t.Fatal(err)
	}
	_, err = v.VerifyContext(ctx, string(start))
	if !errors.Is(err, token.ErrInvalidToken) || !errors.Is(err, token.ErrRunClosed) {
		t.Fatalf("closed: %v", err)
	}
	_, err = v.VerifyContext(ctx, string(answer))
	if !errors.Is(err, token.ErrRunClosed) {
		t.Fatalf("an answer token of a closed run: %v", err)
	}

	broken := plain.WithRecords(failingRecords{})
	_, err = broken.VerifyContext(ctx, string(start))
	if !errors.Is(err, token.ErrRecordsUnavailable) || errors.Is(err, token.ErrInvalidToken) {
		t.Fatalf("failed lookup: %v", err)
	}
	if _, err := v.WithRecords(nil).Verify(string(start)); err != nil {
		t.Fatalf("nil records turns the check off: %v", err)
	}
	if _, err := v.VerifyContext(ctx, "not a token"); !errors.Is(err, token.ErrInvalidToken) {
		t.Fatalf("bad token: %v", err)
	}
}
