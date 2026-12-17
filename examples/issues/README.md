# issues

An example app with two Dive tools over a small in-memory issue tracker: `create_issue` and `get_issue`. It also has the `file_issue` plan that calls them, and a server that starts runs and serves the tools.

| Path | What |
| --- | --- |
| `issues.go` | The tools, defined with the `tools` package |
| `runs.go` | `Runs.Start`: mints a start token, opens a run record with who started the run and why, starts `file_issue`, and closes the record when the run ends |
| `.dive/` | The generated tool files and the `file_issue` plan |
| `plans/` | Typed wrappers generated from `.dive/plans` |
| `cmd/issues` | `issues serve` (the app) and `issues start` (starts a run through the app and follows it) |
| `compose.yaml`, `Dockerfile` | The app beside `dive serve`, for local development |

`issues serve` listens on `:8080`:

- `POST /runs` starts a run. The body is `{"tenant", "user", "role", "reason", "input": {"title"}}`. A real app takes the user from its session instead.
- `/dive/tools/` serves the tools. A call needs a token whose run has an open record, so the tools only serve runs the app started and stop serving a run once it ends.

## Run it with Compose

```bash
cd examples/issues
docker compose up -d --build
docker compose exec app issues start
docker compose exec app issues start -user vic@example.com -role viewer
docker compose down -v
```

The first `start` files an issue and prints the run's entries and result. The second fails, because `create_issue` refuses viewers. `docker compose logs app` shows each tool call with the run's record reason. `podman compose` works too.

- `dive` runs `ghcr.io/loon-rocks/dive` at `DIVE_VERSION`, the version this repository's `mise.toml` pins (v0.20.0 by default), as `dive serve --dev-key` on `127.0.0.1:8081`. It reads this directory's `.dive/` read-only, and calls the tools at `APP_URL=http://app:8080`, which `.dive/config.toml` lists in `[http].token_origins`.
- `app` is built from the repository root and listens on `127.0.0.1:8080`.
- The two share the development key through the `dev-key` volume: `dive serve` creates it on first start, and the app reads it to verify tokens and to sign its own. `docker compose down -v` deletes it.
- The image is `linux/amd64` only, so on an Apple silicon Mac it runs under emulation.
- `issues start` runs inside the app container because it signs with that same key. A dev key on your machine is a different key, so `dive serve` in the container would refuse its tokens.

The Compose file has no Postgres: no released Dive has a Postgres store yet, so `dive serve` keeps its runs in its container. The run records are in memory too, and a restart of `app` forgets them.

## Regenerate

After changing a tool or the plan, run `mise run generate` from the repository root. `mise run generate:check` fails when the files are stale.
