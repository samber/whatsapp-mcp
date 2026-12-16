# Trim tools, add user stats and sentiments: plan

Spec: `docs/superpowers/specs/2026-12-01-trim-tools-user-stats-design.md`. Tool count: 90 to 79.

## Common rules

- Work in the worktree only. Commit after each task, Conventional Commits, body explains why.
- Run every gate of the root `CLAUDE.md` before each commit (`gofmt -l .`, `go vet ./...`, `make lint`, `make test`, generated-client check).
- Change the generated client only through `internal/trakt/endpoints.txt` + `make generate`; commit `openapi.filtered.json` and `api/api.gen.go` together.
- Remove an endpoint from `endpoints.txt` only when no Go code outside `internal/trakt/api` calls its generated method any more.
- Keep existing tests for kept behavior; update their expectations, never delete them to pass.
- New tool tests: Trakt error kinds (404, 401, 420, 423, 426, 429, 5xx, malformed body), plus pivot values. Follow the neighbouring `*_test.go` harness.
- Comments describe current code only. No magic values: named constants with a one-line "why".

## Task 1: remove 10 tools

1. Delete the registrations, handlers, argument and output types used only by: `list_genres`, `list_countries`, `list_languages`, `list_certifications`, `list_networks` (`reference.go`), `list_translations`, `list_watching` (`item_info.go`, per-type handlers in `movie_extras.go`, `show_extras.go`, `seasons.go`, `episodes.go`), `list_aliases` (`movie_show.go`), `list_playback_progress`, `remove_playback_item` (`history.go`).
2. Delete their tests and test data.
3. Drop the now-unused endpoints: `/genres/{type}`, `/countries/{type}`, `/languages/{type}`, `/certifications/{type}`, `/networks`, the 4 `translations` paths, the 2 `aliases` paths, the 4 `watching` paths, `GET /sync/playback`, `GET /sync/playback/movies`, `GET /sync/playback/episodes`, `DELETE /sync/playback/{id}`. Check callers first; keep any endpoint still called. Run `make generate`.
4. Update `server.go` instructions and `instructions_test.go`.
5. Set the count test to the current count (80); task 2 and later adjust it.
6. Commit: `refactor(tools): remove reference, translation, watcher and playback tools`.

## Task 2: merge charts into `list_popular`

1. In `rankings.go`, give `list_popular` a `metric` argument (`popular` default, `favorited`, `played`, `watched`) and an optional `period` per the spec. Reuse `favoritedHandlers`, `playedHandlers`, `watchedHandlers`.
2. Refuse `period` with metric `popular` (invalid-argument error naming `period`). Refuse an unknown `metric`.
3. Output `{type, metric, item}`.
4. Remove `list_favorited`, `list_played`, `list_watched` registrations. Move their tests to `list_popular` with each metric; add tests: default metric, each metric with and without period, `period` with `popular`, unknown metric, unknown period.
5. Update `server.go` instructions, `list_user_watched` description (`history.go`), `chartNote`.
6. Count test: 77. Commit: `refactor(tools): merge favorited, played and watched charts into list_popular`.

## Task 3: add `get_user_stats`

1. Add `GET /users/{id}/stats` to `endpoints.txt`; `make generate`.
2. New tool per the spec, called with id `me`. VIP check only when every count is 0, through `GET /users/settings` (already generated; see `internal/trakt/upstream.go` for the settings shape).
3. Tests: VIP user with data (1 Trakt call), all zeros + non-VIP (VIP error, 2 calls), all zeros + VIP (zeros returned, 2 calls), settings call failing, every error kind. Mutation check: remove the VIP branch, a test must fail.
4. Update `get_stats` description and `server.go` instructions.
5. Count test: 78. Commit: `feat(tools): add get_user_stats`.

## Task 4: add `get_sentiments`

1. Add `GET /movies/{id}/sentiments` and `GET /shows/{id}/sentiments`; `make generate`.
2. New tool per the spec, movie-or-show reference as in `list_studios`. `boundText` on `sentiment`, `untrustedNote` in the description.
3. Tests: movie, show, empty lists, wrong type (season), bad id, error kinds, overlong sentiment bounded.
4. Count test: `TestRegistryHas79Tools`. Commit: `feat(tools): add get_sentiments`.

## Task 5: sync docs and packages

1. README: tool count and tables.
2. `site/src/data/site.ts` `TOOLS`; run the site gates in `site/CLAUDE.md` (`npm ci` first if `node_modules` is missing; report if network blocks it).
3. Bump `version` in `plugin/openai/plugin.json`, run `make plugin-openai`.
4. Root `CLAUDE.md`: test name.
5. Commit: `docs: sync tool lists after trimming to 79 tools`.
