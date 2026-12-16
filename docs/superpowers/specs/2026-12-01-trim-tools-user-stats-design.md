# Trim tools, add user stats and sentiments: design

## Intent

Remove tools that an assistant rarely needs, merge the period charts into `list_popular`, and add two read tools users ask for: their own watch stats and the review sentiments of a movie or TV show. The registry goes from 90 to 79 tools.

## Goals

- Remove 10 tools: `list_genres`, `list_countries`, `list_languages`, `list_certifications`, `list_networks`, `list_translations`, `list_aliases`, `list_watching`, `list_playback_progress`, `remove_playback_item`.
- Merge `list_favorited`, `list_played` and `list_watched` into `list_popular` with a `metric` argument (3 tools removed).
- Add `get_user_stats` and `get_sentiments`.
- Drop every endpoint no tool calls any more from `endpoints.txt`, and regenerate the client.

## Non-goals

- Year in review (`/users/{id}/yir/*`), month in review (`/users/{id}/mir/*`) and awards (`/awards*`, `*/awards`). Trakt limits them to its official apps.
- A `collected` metric (`/movies|shows/collected/{period}`).
- Stats of other users. `get_user_stats` reads the connected user only.
- Combined multi-call tools. They are a separate proposal.

## Why these removals

- Reference data (genres, countries, languages, certifications, networks): no tool takes these values as a filter, so the model has no use for them.
- Translations and aliases: the model translates by itself; alternative titles rarely answer a user question.
- `list_watching`: lists random strangers watching an item now.
- Playback progress: only filled for users who scrobble from a media center, which this server does not support.

## Tool changes

### `list_popular` with `metric`

- `metric`: `popular` (default), `favorited`, `played` or `watched`.
- `period`: `daily`, `weekly` (default), `monthly`, `yearly` or `all`. Valid only with `favorited`, `played` and `watched`. With `popular`, a non-empty `period` is refused with an invalid-argument error that says so.
- Output: `{type, metric, item}`. `item` keeps today's shape for each metric (`Listing[Movie]`/`Listing[Show]` for `popular`; the existing favorited, played and watched row types otherwise).
- The description explains each metric in one clause, keeps `chartNote` (Trakt-wide, not the user's own) and points "my most watched" to `list_user_watched`.

### `get_user_stats` (Read)

- No arguments. Calls `GET /users/me/stats`.
- Output: movies, shows, seasons and episodes counters (plays, watched, minutes, collected, ratings, comments, as Trakt returns them), network (friends, followers, following) and the ratings total and distribution.
- VIP: Trakt answers `200` with every count at `0` for non-VIP users. When every count is `0`, call `GET /users/settings` and, if `user.vip` is false, return the `KindVIPRequired` error. A VIP user with no activity gets the zeros. This keeps the common path at one Trakt call.
- Description: the user's own totals (hours watched, plays, ratings), needs Trakt VIP; Trakt-wide counters of one item are in `get_stats`.

### `get_sentiments` (Read)

- Arguments: `type` (`movie` or `show`) and `id`, the movie-or-show reference already used by `list_studios`.
- Calls `GET /movies/{id}/sentiments` or `GET /shows/{id}/sentiments`.
- Output: `good` and `bad` lists of `{sentiment, comment_ids}`, `comment_count`, `analyzed_at`.
- `sentiment` is text derived from other users' comments: treat it as untrusted, bound it with `boundText` and add `untrustedNote` to the description. `comment_ids` can be passed to `get_comment`.

## Other changes

- `internal/tools/server.go` instructions: drop removed names; add `get_user_stats` to "the user's own" list; replace `list_watching, list_watched, list_played, list_favorited` with `list_popular` in the Trakt-wide list.
- `get_stats` description: point the user's own totals to `get_user_stats`.
- `TestRegistryHas90Tools` becomes `TestRegistryHas79Tools`. Update `instructions_test.go` lists.
- README tool tables and count, `site/src/data/site.ts` `TOOLS`, `plugin/openai/plugin.json` version bump and `make plugin-openai`, CLAUDE.md test name.

## Risks

- Removing an endpoint still called by another tool breaks the build: remove only endpoints with no caller left (check generated client usage with `grep`).
- `list_popular` output gains `metric`: existing tests that assert the exact JSON must be updated, not deleted.
