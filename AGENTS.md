## Tooling

- Prefer Makefile targets instead of invoking `go`, `npm`, or other build/test tooling directly.
- If external Go dependencies change, run `make vendors`.
- If SQLite queries or migrations change, run `make sqlc` and verify with `make vet-sqlc-local`.
- If unsure which command to use, check `Makefile`, `.gitlab-ci.yml`

## Code

- Packages go to `pkg/` dir (e.g. common code will be in `pkg/commonn/`), executables go to `cmd/` dir.
- Prefer the simplest minimal working solution. Do not over-engineer.
- Add comments only when necessary (keep them concise and to the point). Prefer logging over explanatory comments where appropriate. Comments can wrap at 120 chars.
- Fix failures before continuing. Do not ignore or skip errors.
- In Go initialize structs one field per line
- Prefer using pre-allocated package-level errors over `errors.New` or `fmt.Errorf` inside functions

### Docs

- Do not word-wrap text in `docs/` directory

### Database

- Database migrations use `golang-migrate` library and are run by the application.
- SQLite access uses generated `sqlc` code.
- In `pkg/db/business_impl.go`, getter methods use:
  - `Retrieve...` for normal getters.
  - `GetCached...` for cache-only getters.
- SQL query names may still use `Get...`.

## Tests

- Before declaring work complete, all unit and integration tests relevant to the change must pass.
- Do not use underscores in Go test names.
- Unit tests: `make test-unit`
- Do not add DB methods only for tests unless existing DB methods plus test helpers cannot reasonably be used.

## Output

- No sycophantic openers or closing fluff.
- No em dashes, smart quotes, or Unicode. ASCII only.
- Be concise. If unsure, say so. Never guess.

## Override Rule

- User instructions always override this file.
