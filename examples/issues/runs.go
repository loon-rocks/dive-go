package issues

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	dive "github.com/loon-rocks/dive-go"
	"github.com/loon-rocks/dive-go/examples/issues/plans"
	"github.com/loon-rocks/dive-go/token"
)

// Who is the user a run acts for. A real app takes it from the signed-in
// session; the example takes it from the request.
type Who struct {
	Tenant string `json:"tenant"`
	User   string `json:"user"`
	Role   string `json:"role,omitempty"`
}

// Runs starts file_issue runs on dive serve and keeps a [token.RunRecord]
// of each: it opens the record when it mints the start token and closes it
// when the run ends, so the tools refuse the token from then on. Pass the
// same Records to [token.Verifier.WithRecords] in the tool handler.
type Runs struct {
	// Client starts and follows the runs.
	Client *dive.Client

	// Signer mints the start and read tokens.
	Signer *token.Signer

	// Records keeps the run records.
	Records token.RunRecords

	// Log receives a line when a run ends or can't be followed. Nil means
	// [slog.Default].
	Log *slog.Logger

	// TTL is the start token's TTL. Zero means [token.DefaultTTL].
	TTL time.Duration
}

// Start opens a record of a file_issue run for who, with reason, starts
// the run and returns it without waiting. A goroutine follows the run and
// closes the record when it ends, or when it can't follow it any more. When
// the start fails, Start closes the record before returning the error.
func (r *Runs) Start(ctx context.Context, who Who, reason string, in plans.FileIssueInput) (*dive.Run, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, errors.New("issues: a run needs a reason")
	}
	var extra map[string]any
	if who.Role != "" {
		extra = map[string]any{"role": who.Role}
	}
	start, runID, err := r.Signer.Start(token.StartClaims{Plan: plans.PlanFileIssue, Tenant: who.Tenant, User: who.User, TTL: r.TTL, Extra: extra})
	if err != nil {
		return nil, err
	}
	read, err := r.Signer.Reader(token.ReadClaims{Tenant: who.Tenant, User: who.User, Scopes: []string{"runs:read"}, TTL: r.TTL})
	if err != nil {
		return nil, err
	}
	if err := r.Records.Open(ctx, token.RunRecord{RunID: runID, Tenant: who.Tenant, User: who.User, Plan: plans.PlanFileIssue, Reason: reason}); err != nil {
		return nil, err
	}
	run, err := plans.New(r.Client).StartFileIssue(ctx, start, in)
	if err != nil {
		_ = r.Records.Close(context.WithoutCancel(ctx), runID)
		return nil, err
	}
	go r.closeWhenDone(context.WithoutCancel(ctx), read, run.ID)
	return run, nil
}

func (r *Runs) closeWhenDone(ctx context.Context, read token.Token, runID string) {
	log := r.Log
	if log == nil {
		log = slog.Default()
	}
	view, err := r.Client.Wait(ctx, read, runID)
	if err != nil {
		log.WarnContext(ctx, "closing the record of a run that can't be followed", "run_id", runID, "error", err)
	} else {
		log.InfoContext(ctx, "run ended", "run_id", runID, "status", view.Status)
	}
	if err := r.Records.Close(ctx, runID); err != nil {
		log.ErrorContext(ctx, "couldn't close a run record", "run_id", runID, "error", err)
	}
}
