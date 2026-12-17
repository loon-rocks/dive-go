# dive-go

Go SDK for [Dive](https://loon.rocks) as a service. Define Dive tools as Go functions, serve them over HTTP, and start, watch, answer and cancel plan runs on `dive serve`.

```bash
go get github.com/loon-rocks/dive-go
```

Go 1.23 or later, and Dive v0.20.0 or later: `kind: http` tool files and dev identities are new in v0.20.0. Answering questions (`Client.Answer`, `WithSuspended`, the `queued` and `suspended` statuses) and chat (`Signer.Turn`) need a Dive built from `main` until the next release.

| Package | For |
| --- | --- |
| `github.com/loon-rocks/dive-go/tools` | Defining tools, generating their `.dive/tools/` files, and serving them |
| `github.com/loon-rocks/dive-go/token` | Minting and verifying run tokens |
| `github.com/loon-rocks/dive-go` (package `dive`) | The `dive serve` client |
| `cmd/dive-go-plans` | Generates typed start wrappers from `.dive/plans/*.yaml` |

`examples/issues` is a complete app: two tools, one plan, the generator, the drift test, run records, and a small server with a Compose file that runs it beside `dive serve`. See [its README](examples/issues/README.md). `examples/chat` chats with agents through openai-go; it is a module of its own, so dive-go doesn't depend on openai-go.

## Define tools

```go
type CreateIssueInput struct {
	Title    string `json:"title" jsonschema:"One-line summary of the problem"`
	Priority string `json:"priority,omitempty" jsonschema:"low, normal or urgent"`
}

type CreateIssueOutput struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

func DiveTools(store *Store) *tools.Registry {
	r := tools.New()
	tools.Add(r, tools.Def{
		Name:        "create_issue",
		Description: "Creates an issue in the tenant's tracker and returns its id and URL.",
	}, func(ctx context.Context, in CreateIssueInput) (CreateIssueOutput, error) {
		call := tools.CallFrom(ctx)
		if call.Claims["role"] == "viewer" {
			return CreateIssueOutput{}, tools.Errorf("viewers can't create issues")
		}
		issue := store.Create(call.Tenant, call.User, in.Title, call.IdempotencyKey)
		return CreateIssueOutput{ID: issue.ID, URL: issue.URL}, nil
	}, tools.Retry(3), tools.Schema(func(in, out *jsonschema.Schema) {
		in.Properties["priority"].Enum = []any{"low", "normal", "urgent"}
	}))
	return r
}
```

- Schemas are reflected with [google/jsonschema-go](https://github.com/google/jsonschema-go): `json` tags name properties, a field without `omitempty` is required, and the `jsonschema` tag is the description. Use `tools.Schema` for anything tags can't say, such as enums.
- Options: `tools.ReadOnly()`, `tools.Retry(attempts)`, `tools.Timeout(d)` and `tools.Schema(fn)`.
- `tools.CallFrom(ctx)` returns the run id, tenant, user, plan, extra claims, idempotency key, call path and `traceparent`, and `Dev` for a token signed by the local dev key.
- Errors answer with `{"error":{"code","message"}}`, and Dive tells the model which kind of failure it was:

  | The tool | Status | `code` | Dive retries |
  | --- | --- | --- | --- |
  | returns `tools.Errorf(...)` | 422 | `refused` | no |
  | returns `tools.Unavailable(...)`, optionally through `tools.RetryAfter(err, d)` | 503 | `unavailable` | yes, per `tools.Retry` |
  | runs past `tools.Timeout(d)` | 504 | `timeout` | yes, per `tools.Retry` |
  | returns any other error, or panics | 500 | `internal`, with a `ref` | never |

  A 500 carries only a generic message and a short `ref`; the real error goes to `HandlerOptions.Logger` under the same `ref`.
- Tool names are lowercase letters, digits and `_`. Dive calls them `user__<name>`.

## Generate the tool files

Add a generator program and a test:

```go
//go:generate go run ./cmd/divetools

package main

func main() {
	if err := app.DiveTools(nil).Generate(".dive/tools"); err != nil {
		log.Fatal(err)
	}
}
```

```go
func TestDiveToolFilesMatchCode(t *testing.T) {
	if err := app.DiveTools(nil).Check("../../.dive/tools"); err != nil {
		t.Fatal(err)
	}
}
```

`Generate` writes one `kind: http` file per tool, marked `generated: dive-go`, with the same bytes on every run. It removes generated files for tools no longer in code and refuses to overwrite a file it didn't generate. `Check` fails with a per-file diff when the directory and the code disagree, so CI catches a forgotten `go generate`.

The URL in each file is `${APP_URL}/dive/tools/<name>`. Set `APP_URL` beside `dive serve`, or change the base with `tools.New(tools.BaseURL("..."))`.

## Serve the tools

```go
verifier := token.NewVerifier(appPublicKey, token.Issuer("https://app.example.com"))
if os.Getenv("DIVE_ENV") != "production" {
	verifier = verifier.WithDev(token.DevKey())
}

mux.Handle("/dive/tools/", app.DiveTools(store).Handler(tools.HandlerOptions{
	Verifier: verifier,
	RunOpen:  func(ctx context.Context, runID string) bool { return runs.Open(ctx, runID) },
	Wrap:     func(h http.Handler) http.Handler { return otelhttp.NewHandler(h, "dive-tools") },
}))
```

The handler serves `POST /dive/tools/{name}`. Every call needs the run's start token: none, one that doesn't verify, a reader token (no `jti`) or a `Dive-Run-Id` that isn't the token's `jti` is a 401 `unauthorized`. An unknown tool is a 404 `unknown_tool`. The body must match the tool's input schema, with no unknown fields, or it's a 400 `invalid_input`. A `NewVerifier` that trusts a key needs `token.Issuer`.

## Run tokens

```go
signer, err := token.NewSigner(privateKey, token.Issuer("https://app.example.com"), token.Audience("dive"))

start, runID, err := signer.Start(token.StartClaims{Plan: "triage", Tenant: org.ID, User: user.Email, TTL: time.Hour})
read, err := signer.Reader(token.ReadClaims{Tenant: org.ID, User: user.Email})
answer, err := signer.Answer(token.AnswerClaims{RunID: runID, Plan: "triage", Tenant: org.ID, User: user.Email, TTL: time.Hour})
turn, turnID, err := signer.Turn(token.TurnClaims{Session: conversationID, Tenant: org.ID, User: user.Email})
```

- Keys: Ed25519 (EdDSA), P-256 (ES256) or RSA (RS256). `token.ParsePrivateKeyPEM` and `token.ParsePublicKeyPEM` read PEM files.
- A start token carries `iss`, `aud`, `sub`, `tenant`, `iat`, `exp`, `plan` and a fresh UUID `jti`, which becomes the run's id. `StartClaims.Extra` adds top-level claims, such as a role.
- A read token carries `scope`, by default `plans:read runs:read runs:cancel` (`token.DefaultReadScopes`). `token.ChatScopes` is `models:read conversations:write runs:read runs:cancel`, for an OpenAI client. Each scope has a constant, such as `token.ScopeModelsRead`.
- An answer token has a start token's claims with a fresh `jti` of its own, and the run's id in a `run` claim. It must be for the user who started the run and the run's plan. Mint a new one for every answer: dive serve refuses a `jti` that started a run or brought an earlier answer. From the answer on, the run's tools receive it in place of the start token, and `Claims.RunID` and `tools.Call.RunID` still name the run.
- A turn token carries `session`, the conversation's id, and a fresh UUID `jti`, which becomes the turn's run id and its OpenAI Response id. Mint one per chat turn.
- TTL defaults to one hour. Set a start token's TTL above your longest plan.
- `token.Token` redacts itself in `fmt`, `slog` and JSON. Use `string(tok)` only where the raw value must go.

### Run records

Keep a record of each run the app starts, keyed by the start token's `jti`, and make the tools refuse a token whose run has no open record:

```go
records := token.NewMemoryRecords() // or your own token.RunRecords on your database

start, runID, err := signer.Start(token.StartClaims{Plan: "triage", Tenant: org.ID, User: user.Email})
err = records.Open(ctx, token.RunRecord{RunID: runID, Tenant: org.ID, User: user.Email, Plan: "triage", Reason: "opened from the support form"})
run, err := client.Start(ctx, start, "triage", input)
// when client.Wait returns:
err = records.Close(ctx, runID)

mux.Handle("/dive/tools/", app.DiveTools(store).Handler(tools.HandlerOptions{
	Verifier: verifier.WithRecords(records),
}))
```

- `RunRecords` has three methods: `Open`, `Lookup` and `Close`, all by run id. `MemoryRecords` is the in-memory implementation, for tests and examples. The SDK ships no database implementation.
- With `WithRecords`, a start token, or any token with a `jti`, needs an open record, looked up by `Claims.RunID`: the `jti`, or an answer token's `run` claim. A chat app that wants records opens one per turn, keyed by the turn's id. A missing record is a 401 (`ErrNoRecord`), and so is a closed one (`ErrRunClosed`). Both wrap `ErrInvalidToken`. A failed lookup wraps `ErrRecordsUnavailable`, and the tool handler answers it with a 503 `unavailable` with a logged `ref`, which Dive retries. Read tokens aren't checked.
- The tool reads the record as `tools.CallFrom(ctx).Record`, or `Claims.Record` after `Verifier.VerifyContext`.
- `examples/issues` opens a record in `issues.Runs.Start` and closes it when `Wait` returns.

### Development

`dive serve --dev-key`, desktop and the CLI sign tokens with a local Ed25519 key at `~/.local/share/dive/serve/dev-key.pem`.

| Function | Reads | Use |
| --- | --- | --- |
| `token.DevKey()` | `DIVE_DEV_PUBLIC_KEY` (PEM text or a path), else `dev-key.pub.pem`, else the public half of `dev-key.pem` | Trust dev tokens in the tool handler, through `Verifier.WithDev` |
| `token.DevSigner()` | `DIVE_DEV_KEY` (PEM text or a path), else `dev-key.pem` | Mint tokens that `dive serve --dev-key` accepts |

Both refuse to load when `DIVE_ENV=production`. Run `dive serve --dev-key` once to create the key. An app in a container can take the public key through `DIVE_DEV_PUBLIC_KEY`.

## Start and watch runs

```go
client := dive.NewClient(os.Getenv("DIVE_URL"))

run, err := client.Start(ctx, start, "triage", TriageInput{Issue: "ENG-142"})

for entry, err := range client.Entries(ctx, read, run.ID, dive.WithDeltas(func(d dive.Delta) { fmt.Print(d.Text) })) {
	if err != nil {
		return err
	}
	log.Printf("%d %s %s", entry.Seq, entry.Kind, entry.Path)
}

view, err := client.Wait(ctx, read, run.ID)
result, err := dive.Result[TriageResult](view)
```

- `Entries` follows the server-sent event stream until `run_ended`. After a dropped connection it reconnects with `Last-Event-ID`, so no seq is missed or repeated. Options: `dive.After(seq)`, `dive.WithDeltas(fn)`, `dive.MaxReconnects(n)` (default 5) and `dive.ReconnectDelay(d)`.
- `Wait` returns the final `RunView`: status, outcome, result, error and usage. It also returns when an `ask` step suspends the run; see below.
- `Cancel`, `Run`, `Plans` and `Plan` cover the rest of the API.

| Status | Means | `Done()` | `Wait` |
| --- | --- | --- | --- |
| `running` | A process is running the run | no | keeps waiting |
| `queued` | Waiting for any `dive serve` replica to resume it, after a shutdown, a lost process or an answer | no | keeps waiting |
| `suspended` | Stopped at an `ask` step; `Question` says what to answer | no | returns |
| `completed`, `failed`, `cancelled`, `interrupted` | Ended | yes | returns |

### Answer questions

An `ask` step suspends a run until the user who started it answers:

```go
view, err := client.Wait(ctx, read, run.ID)
for err == nil && view.Status == dive.StatusSuspended {
	q := view.Question
	approval := askTheUser(q.Prompt, q.Schema, q.Default)
	answer, err := signer.Answer(token.AnswerClaims{RunID: view.ID, Plan: view.Plan, Tenant: org.ID, User: user.Email, TTL: time.Hour})
	if err != nil {
		return err
	}
	if _, err := client.Answer(ctx, answer, view.ID, q.Path, approval); err != nil && !errors.Is(err, dive.ErrNotAsking) {
		return err
	}
	view, err = client.Wait(ctx, read, run.ID)
}
```

- `Question` has the step's `Path`, the rendered `Prompt`, the `Schema` the answer must match and its `Default`, if any. `dive serve` never applies the default on its own.
- `Answer` returns the run as it stands, normally `queued`; a replica resumes it within seconds.
- `Wait` returns a suspended run at once, and while following a run it returns when the stream says the run is suspended. `Entries` doesn't stop there: the stream stays open until the run ends.
- To answer from inside `Entries`, pass `dive.WithSuspended(fn)`. The stream sends the question right after the `ask` entry, or after the replay when it opens on a suspended run, and `fn` gets it as a `dive.Question`. Answer in `fn` and the loop carries on with the `answer` entry and the rest of the run, with no status polling:

  ```go
  answerIt := dive.WithSuspended(func(q dive.Question) {
  	answer, err := signer.Answer(token.AnswerClaims{RunID: run.ID, Plan: "triage", Tenant: org.ID, User: user.Email})
  	if err == nil {
  		_, err = client.Answer(ctx, answer, run.ID, q.Path, askTheUser(q))
  	}
  	if err != nil && !errors.Is(err, dive.ErrNotAsking) {
  		log.Print(err)
  	}
  })
  for entry, err := range client.Entries(ctx, read, run.ID, answerIt) {
  	if err != nil {
  		return err
  	}
  	log.Printf("%d %s", entry.Seq, entry.Kind)
  }
  ```

  A reconnect can send the same question again; the second answer then fails with `dive.ErrNotAsking`.
- `dive.Result` on a suspended run returns an error matching `dive.ErrSuspended`.
- New entry kinds: `dive.KindAsk`, `dive.KindAnswer`, `dive.KindCheckpoint`, `dive.KindRunRequeued` and `dive.KindRunResumed`. Read their fields with `entry.Decode`.

### Errors

| Error | When |
| --- | --- |
| `*dive.APIError` | Any error response. `Code` is a typed constant such as `dive.CodeInvalidInput`; `Problems` lists input problems. |
| `*dive.AlreadyStartedError` | The start token already started a run. `Run` names it, so a retry after a dropped connection finds its run. |
| `dive.ErrIdempotencyViolation` | The token's `jti` already started a run that dive serve didn't name, such as one in another tenant. Use `errors.Is`. |
| `dive.ErrNotAsking` | `Answer` to a run that isn't suspended or waits on another path, such as one already answered. Use `errors.Is`. |
| `dive.ErrAnswerTokenUsed` | `Answer` with a token whose `jti` already started a run or brought an earlier answer, such as the run's start token or a replayed answer. Mint a new one with `Signer.Answer`. Use `errors.Is`. Other answer failures are a `CodeForbidden` (not the run's user, or another plan) or `CodeInvalidInput` (the answer doesn't match `Question.Schema`) `*dive.APIError`. |
| `*dive.AtCapacityError` | The server or tenant is at its run limit. `RetryAfter` says when to retry. The SDK never retries a start itself. |

## Chat with agents

`dive serve` lists a deployment's agents as OpenAI models and runs each chat turn as an OpenAI Response, so an OpenAI client library chats with them unchanged; see Dive's [Chat](https://loon.rocks/docs/serve/chat) docs. dive-go doesn't wrap the Responses API. It mints the tokens:

- A read token with `token.ChatScopes` is the client's API key for `GET /v1/models` and `POST /v1/conversations`.
- Each `POST /v1/responses` needs its own key: a turn token from `signer.Turn`, whose `session` claim is the conversation's id. Its `jti`, the second return value, is the Response's id and the turn's run id.

With [openai-go](https://github.com/openai/openai-go), set the turn token per request with `option.WithAPIKey`:

```go
read, err := signer.Reader(token.ReadClaims{Tenant: org.ID, User: user.Email, Scopes: token.ChatScopes})
oc := openai.NewClient(option.WithBaseURL(diveURL+"/v1/"), option.WithAPIKey(string(read)))

conv, err := oc.Conversations.New(ctx, conversations.ConversationNewParams{})

turn, turnID, err := signer.Turn(token.TurnClaims{Session: conv.ID, Tenant: org.ID, User: user.Email})
resp, err := oc.Responses.New(ctx, responses.ResponseNewParams{
	Model:        "support",
	Input:        responses.ResponseNewParamsInputUnion{OfString: openai.String("Where is order 7?")},
	Conversation: responses.ResponseNewParamsConversationUnion{OfString: openai.String(conv.ID)},
}, option.WithAPIKey(string(turn)))

view, err := client.Wait(ctx, read, resp.ID)
```

[`examples/chat`](examples/chat) wraps this as `chat.NewOpenAI`, `chat.TurnKey` (a turn token as an `option.RequestOption`) and a `Chat` with `Send` and `Stream`, plus a terminal chat in `examples/chat/cmd/chat`. It is a separate module, so importing dive-go never pulls in openai-go.

- A turn's tools receive the turn token: `tools.Call.Session` is the conversation and `RunID` the turn.
- A conversation runs one turn at a time: a turn while another runs gets `409 turn_in_progress`. Reusing a turn token gets `409 idempotency_violation` naming its run.

## Typed plan starts

```go
//go:generate go run github.com/loon-rocks/dive-go/cmd/dive-go-plans -dir .dive/plans -out plans/plans.go -package plans
```

For each plan this writes `<Plan>Input` from its `input_schema`, `<Plan>Result` from its `output_schema`, and methods on `plans.Plans`:

```go
p := plans.New(client)
run, err := p.StartFileIssue(ctx, start, plans.FileIssueInput{Title: "Login fails"})
result, view, err := p.WaitFileIssue(ctx, read, run.ID)
```

Optional properties become pointers, so an unset value is left out and the plan's default applies. When an `ask` step suspends the run, `Wait<Plan>` returns the view with its `Question` and an error matching `dive.ErrSuspended`.

## Check `.dive/` in CI

[`templates/dive-checks.yaml`](templates/dive-checks.yaml) is a GitHub Actions workflow for an app repository that commits a `.dive/` directory. It runs `dive config check`, `dive agent validate` when there are agents, and `dive plan validate` for each plan, inside the `ghcr.io/loon-rocks/dive` image at the version you pin. That catches a config, agent or plan the pinned Dive won't load, or a plan step naming a tool that doesn't exist. Copy it to `.github/workflows/` and keep the image tag at the Dive version you deploy.

## Development

| Target | Does |
| --- | --- |
| `mise run build` | `go build ./...`, and the same in `examples/chat` |
| `mise run test` | `go test -race ./...`, and the same in `examples/chat` |
| `mise run lint` | gofmt, `go vet` and staticcheck |
| `mise run generate` | Regenerates `examples/issues` |
| `mise run generate:check` | Fails if `examples/issues` is stale |
| `mise run openapi:drift` | Diffs the wire types' copy of `openapi.json` against dive at `DIVE_OPENAPI_REF` |
| `mise run e2e` | Runs the client against a local `dive serve --dev-key` |

`mise run e2e` needs `dive` on `PATH`, or `DIVE_BIN` set to a dive binary. It runs `dive serve` with a temporary `HOME`, so it never touches your config or data directory. The answer and chat tests need a dive built from `main` and skip otherwise. With `DIVE_BIN` set, the script also starts a fake OpenAI-compatible model (`internal/e2e/fakellm`) for a `support` agent, and runs `examples/chat`'s test against the same server:

```bash
DIVE_BIN=/path/to/dive/target/debug/dive mise run e2e
```

`DIVE_OPENAPI_REF` pins the dive commit whose `openapi.json` the wire types follow. It is a `main` commit while the SDK covers unreleased API; set it back to `DIVE_VERSION` once that API ships.
