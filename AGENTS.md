# AGENTS.md

Rules for coding agents working in this repository.

## Project

agent-poke sends a small real model request to OpenAI (ChatGPT plan) and Claude so that their
5-hour usage windows open early. Check-ins run on a schedule, within optional active hours.
It is a Go service with a server-rendered UI.
Behavior, deployment and assumptions are described in `README.md`.

- Go, standard library only. Do not add module dependencies.
- The UI is `net/http`, `html/template`, one CSS file and a little vanilla JS, all embedded. No
  framework, no external assets, and no inline script or style, because the CSP blocks them.
- State is one JSON file, `state.json`, in `DATA_DIR`. There is no database.

## Layout

- `cmd/agent-poke`: commands `serve` (default) and `healthcheck`, and the wiring.
- `internal/config`: environment variables.
- `internal/store`: settings, credentials, runtime state and history.
- `internal/checkin`: check-in results, next due time, and the runner that records runs.
- `internal/scheduler`: starts the providers that are due.
- `internal/openai`: device code login, token refresh, check-in and usage requests.
- `internal/claude`: runs the `claude` CLI and reads its output.
- `internal/notify`: Telegram failure messages.
- `internal/text`: truncation and redaction helpers.
- `internal/web`: HTTP handlers, templates and static files.

## Hard rules

- Never print, log, render or commit a secret: provider tokens, the Telegram URL, `.env` files or
  the content of `DATA_DIR`. Text that comes from a provider goes through `text.Redact` before it
  is stored, logged or sent.
- Tests must not call real providers or Telegram, and must not run the real `claude` CLI. Use
  `httptest` servers, fakes and fake scripts, with fake tokens.
- Do not log in or press "Run now" on a local instance unless the user asks. Both use the
  user's subscription.
- Build one `openai.Client` per process. It serializes token refreshes, and a refresh token works
  only once.
- The UI has no authentication. Do not publish a host port or remove the cross-origin protection.
- State changes in the UI are POST requests that end in a 303 redirect. Flash messages come from
  a fixed set of keys.
- Do not use the em dash character or a spaced hyphen as punctuation in code, UI text or docs.

## Runtime model

- Local development runs through mise without Docker. `mise.toml` pins the runtime in `[tools]` and defines the tasks.
- Use `mise run <task>`. Do not call runtimes or package managers directly when a task exists.
- Do not use Docker locally for the app, except to verify a change to the image or to `compose.yml`.
- The server runs only the Docker image built from `Dockerfile` via `compose.yml`.
- The Go version pinned in `mise.toml` must match the version used in the Dockerfile build stage.

| Task | Purpose |
| --- | --- |
| `dev` | Run the service on 127.0.0.1:8080 with state in `./data` |
| `build` | Build `bin/agent-poke` |
| `format` | Format the code |
| `lint` | Run golangci-lint |
| `test` | Run the tests with the race detector |
| `check` | Verify format, lint and tests |

## Formatter and linter

gofmt and golangci-lint are mandatory. The config is `.golangci.yml` and the version is pinned in
`mise.toml`. If another language is introduced, set up its standard formatter and linter in the
same change and wire them to the tasks `format`, `lint` and `check`.

`check` must not modify files. Run `mise run check` before reporting work as done.

## Size limits

- A source file stays at or under 400 lines. Exceed this only in an exceptional case, and state
  the reason in a comment at the top of the file.
- Split by responsibility before a file reaches the limit.
- A function has one responsibility and stays around 50 lines or fewer.
- A function takes at most about 4 parameters and nests about 3 levels deep at most.
- `.golangci.yml` enforces these limits. Do not loosen them to make a change pass.
- Generated files, lockfiles, migrations, and vendored code are exempt. Exclude them in the
  linter config.

## Project notes

- Deployment details are in `README.md`.
- Do not commit secrets or `.env` files.
- `.dockerignore` is an allowlist. Update it when adding files the image needs.
