// Package dive is a client for the HTTP API of dive serve, the process
// that runs Dive plans as a service. It starts plan runs, follows their
// entries as they are written, waits for them to end, answers the
// questions they stop to ask, and cancels them.
//
// The packages beside it cover the rest of an app that uses Dive:
// [github.com/loon-rocks/dive-go/token] mints the run tokens that every
// request carries, and [github.com/loon-rocks/dive-go/tools] serves the
// app's own tools to the runs.
//
// # Starting a run
//
// Create a [Client] with [NewClient] and the address of dive serve. Mint a
// start token for the plan with [token.Signer.Start] and pass it to
// [Client.Start] with the plan's input:
//
//	client := dive.NewClient("http://127.0.0.1:8081")
//	start, _, err := signer.Start(token.StartClaims{Plan: "triage", Tenant: "acme", User: "ada@example.com"})
//	if err != nil {
//		return err
//	}
//	run, err := client.Start(ctx, start, "triage", TriageInput{Issue: "ENG-142"})
//
// Start returns once dive serve accepts the run. The start token's jti is
// the run's id, and a token starts at most one run: starting again with
// the same token returns an [*AlreadyStartedError] naming the first run,
// so a start whose response was lost can be retried with the same token.
//
// # Following a run
//
// The other methods take a read token from [token.Signer.Reader].
// [Client.Entries] returns an iterator over the run's entries that follows
// the run live and ends after the entry of kind [KindRunEnded]. It
// reconnects after a dropped connection without missing or repeating an
// entry:
//
//	for entry, err := range client.Entries(ctx, read, run.ID) {
//		if err != nil {
//			return err
//		}
//		fmt.Println(entry.Seq, entry.Kind, entry.Path)
//	}
//
// [Client.Wait] blocks until the run ends and returns its final
// [RunView]; [Result] decodes the plan's output. [Client.Run] reads a run
// without waiting, and [Client.Cancel] asks dive serve to stop it.
//
// A run whose process shuts down or is lost goes [StatusQueued], and
// another dive serve process resumes it; Wait and Entries keep going
// through it.
//
// # Answering questions
//
// An ask step suspends a run until the user who started it answers. Wait
// returns early with [StatusSuspended], and [RunView.Question] says what
// to answer. Answer with [Client.Answer] and a new token from
// [token.Signer.Answer] for every answer, then wait again:
//
//	view, err := client.Wait(ctx, read, run.ID)
//	for err == nil && view.Status == dive.StatusSuspended {
//		answer, err := signer.Answer(token.AnswerClaims{RunID: view.ID, Plan: view.Plan, Tenant: "acme", User: "ada@example.com"})
//		if err != nil {
//			return err
//		}
//		if _, err := client.Answer(ctx, answer, view.ID, view.Question.Path, Approval{OK: true}); err != nil {
//			return err
//		}
//		view, err = client.Wait(ctx, read, run.ID)
//	}
//
// To answer while following a run's entries, pass [WithSuspended] to
// [Client.Entries]: the stream sends the question as soon as the run is
// suspended, and carries on with the answer and the rest of the run.
//
// # Errors
//
// An error response from dive serve is an [*APIError] whose [Code] says
// what went wrong. [*AlreadyStartedError] and [*AtCapacityError] wrap an
// APIError for the two cases a caller usually handles on its own.
// [ErrNotAsking] matches an answer to a run that no longer waits on that
// question, [ErrAnswerTokenUsed] an answer whose token was already used,
// and [ErrSuspended] the error [Result] returns for a suspended run.
//
// # Chat
//
// dive serve also chats with a deployment's agents through the OpenAI
// models, conversations and responses endpoints. Use an OpenAI client
// library for those, with a read token holding [token.ChatScopes] as its
// API key and a token from [token.Signer.Turn] as the key of each
// Responses request; examples/chat does it with openai-go. A turn's
// Response id is its run's id, so [Client.Wait], [Client.Entries] and
// [Client.Cancel] work on it.
//
// # Typed plans
//
// The dive-go-plans command in cmd/dive-go-plans generates a Go file with
// an input and result type and Start and Wait methods for each plan in a
// .dive/plans directory.
package dive
