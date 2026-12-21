# fakegithub

An in-memory fake of the GitHub REST API for auto-watch tests. Test
infrastructure only: no product code imports it.

Tests inject state upstream of the code under test ("a PR was opened", "a
review was left") through domain verbs, and that code reads it back through
endpoints shaped like the real API. The fake models state (repos, PRs,
timelines) and renders responses from it; nothing is a canned response.

One `Server` backs both uses:

- **Go tests** call `fakegithub.Start(t)` and the verb methods.
- **The Docker harness** runs `cmd/fakegithub` as a service and calls the same
  verbs over HTTP under `/_control`.

Stdlib only.

## Go quick start

```go
gh := fakegithub.Start(t)                       // httptest listener, closed with the test
gh.CreateRepo("octo", "demo")
pr, _ := gh.OpenPR("octo", "demo", fakegithub.OpenPROptions{Title: "Add x", Head: "feature"})
gh.Review("octo", "demo", pr.Number, fakegithub.ReviewOptions{Author: "rev", State: fakegithub.ReviewApproved})

// point the code under test at gh.URL, then assert what it asked for
for _, r := range gh.Requests() { ... }         // r.Route, r.Path, r.Query, r.Status, r.Fault
```

`fakegithub.New()` gives the same `Server` with no listener; it is an
`http.Handler`.

## Read endpoints

| Route name        | Endpoint                                      |
|-------------------|-----------------------------------------------|
| `pulls.list`      | `GET /repos/{o}/{r}/pulls`                    |
| `pulls.get`       | `GET /repos/{o}/{r}/pulls/{n}`                |
| `issues.timeline` | `GET /repos/{o}/{r}/issues/{n}/timeline`      |

Behaviour copied from the real API:

- **List parameters**: `state` (`open` default, `closed`, `all`), `sort`
  (`created` default, `updated`), `direction` (default `desc` for `created`,
  `asc` otherwise), `per_page` (default 30, max 100), `page`. Unknown values
  fall back to the defaults with a 200, as GitHub does. `sort=popularity` and
  `long-running` are treated as `created`; `head` and `base` filters are not
  implemented.
- **Pagination**: a `Link` header with `prev`, `next`, `last`, `first` as they
  apply, absent when there is one page. As on GitHub the URLs use the
  `/repositories/{id}/...` form, which the fake also serves, so follow them
  as given.
- **ETag** on every 200. `If-None-Match` with a matching value (weak or strong)
  gets an empty 304. The ETag is a hash of the body, so it changes exactly when
  the body does.
- **Rate limit**: `X-RateLimit-Limit/Remaining/Used/Reset/Resource` on every
  response. Every answered request uses one, a 404 included; a 304 and a
  faulted request use none. The window is one hour of the fake's clock. When
  the quota runs out the answer is the same 403 as the `rate_limit` fault.
- **404**: a missing repo or PR, and any route the fake does not know, get
  GitHub's `{"message":"Not Found","documentation_url":...,"status":"404"}`.
  Every API request is recorded; unknown ones with route `unknown`.

Timeline entry kinds: `committed`, `commented`, `reviewed` (with `state`),
`merged`, `closed`, `reopened`, `head_ref_deleted`. As on the real API a
`committed` entry has no numeric `id` or `created_at` (it has `sha` and
`author.date`), and a `reviewed` entry has `submitted_at`. `node_id` is present
and unique on every kind; use it as the entry key.

Field names come from responses recorded from `mistakenot/auto-stack`
(`testdata/`, scrubbed: bodies, commit messages, emails and app details
removed; the 80-field repository object kept once). Two tests hold the fake to
them:

- `TestShapeMatchesRecordedResponses` compares field names and JSON types with
  `testdata/` on every run.
- `TestContractWithLiveAPI` does the same against the live API. It sends only
  GET requests and is skipped unless asked for:

  ```bash
  AUTOWATCH_GITHUB_CONTRACT=1 GH_TOKEN=$(gh auth token) \
    go test ./internal/testutil/fakegithub/ -run TestContractWithLiveAPI -v
  ```

  `AUTOWATCH_GITHUB_CONTRACT_REPO` (default `mistakenot/auto-stack`) and
  `AUTOWATCH_GITHUB_CONTRACT_PR` (default `168`) choose what to compare with.
  Without a token it uses the anonymous quota.

Known gaps: `head.repo` and `base.repo` carry a subset of the repository
object; values the fake does not model (diff stats, labels, reactions) are
zero; the `reopened` shape is the generic issue-event shape and has not been
checked against a real one (PR 168 has none; point the contract test at a PR
that was reopened to check it).

## Verbs

Each verb is a Go method and a control route. All take the repo and PR number;
all return the PR snapshot (with its timeline) and move `updated_at` to the
time of the verb.

| Go method          | Control route (under `/_control`)                         | Body fields                         | Timeline entries appended |
|--------------------|-----------------------------------------------------------|-------------------------------------|---------------------------|
| `CreateRepo`       | `POST /repos`                                             | `owner`, `name`                     | |
| `OpenPR`           | `POST /repos/{o}/{r}/pulls`                               | `title`, `head`, `author`, `base`, `draft`, `body`, `message` | `committed` |
| `PushCommit`       | `POST /repos/{o}/{r}/pulls/{n}/commits`                   | `message`, `author`                 | `committed`; head moves |
| `Review`           | `POST .../pulls/{n}/reviews`                              | `author`, `state`, `body`           | `reviewed` (`approved`, `changes_requested`, `commented`) |
| `Comment`          | `POST .../pulls/{n}/comments`                             | `author`, `body`                    | `commented` |
| `Merge`            | `POST .../pulls/{n}/merge`                                | `actor`                             | `merged`, `closed` |
| `Close`            | `POST .../pulls/{n}/close`                                | `actor`                             | `closed` |
| `Reopen`           | `POST .../pulls/{n}/reopen`                               | `actor`                             | `reopened` |
| `DeleteHeadBranch` | `POST .../pulls/{n}/delete-head-branch`                   | `actor`                             | `head_ref_deleted` (after `closed`, if the PR was open) |
| `GetPR`            | `GET .../pulls/{n}`                                       |                                     | |

Rules GitHub enforces are enforced: no merging a draft or a closed PR, no
pushing to a closed PR, no reopening a merged PR or one whose head branch is
gone, no second open PR for the same head and base. A rejected verb changes
nothing. Go methods return an error wrapping `ErrNotFound`, `ErrConflict` or
`ErrInvalid`; the control API answers 404, 409 or 400 with
`{"error":{"code","message"}}`, the message saying how to fix it.

Housekeeping:

| Go method                              | Control route                          | Notes |
|----------------------------------------|----------------------------------------|-------|
| `Reset`                                | `POST /reset`                          | drops repos, PRs, faults, requests, quota, ids; fixed clock back to the start |
| `SetClock`, `Advance`, `SetClockStep`, `Now` | `GET`/`POST /clock`              | body: `now` (RFC 3339), `step_seconds`, `advance_seconds` |
| `Requests`, `ClearRequests`            | `GET`/`DELETE /requests`               | API requests only; control requests are never recorded |
| `AddFault`, `Faults`, `ClearFaults`    | `POST`/`GET`/`DELETE /faults`          | see below |
| `SetRateLimit`                         | `POST /rate-limit`                     | body: `limit` |
|                                        | `GET /healthz`                         | for a harness readiness probe |

### The clock

`New` and `Start` use a fixed clock starting at `2026-01-01T00:00:00Z`. A verb
happens at the clock's current time, then the clock moves one step (default one
second) so consecutive verbs get distinct, ordered timestamps. `SetClock(t)`
makes the next verb happen at exactly `t`; `SetClockStep(0)` stops the stepping.
Reads never move the clock. With ids restarting on `Reset`, the same verbs
always produce the same bodies.

`WithRealClock()` (the binary's default) follows the wall clock instead.

## Fault modes

`AddFault(Fault{Kind, Route, Count, ...})`, or `POST /_control/faults`.

- `Route`: a route name from the table above, `unknown`, or empty for every
  API request.
- `Count`: how many requests it applies to; `0` means until `ClearFaults`.
- Faults are tried in the order added; one applies per request.

| Kind                   | Effect | Options (control API field) |
|------------------------|--------|-----------------------------|
| `server_error`         | 500 `{"message":"Server Error"}` | `Status` (`status`): another 5xx |
| `rate_limit`           | primary limit: 403, `X-RateLimit-Remaining: 0` | `ResetAfter` (`reset_after_seconds`): reset this far past the clock; default the window's end |
| `secondary_rate_limit` | 403 with `Retry-After` | `Status` (`status`): 429; `RetryAfter` (`retry_after_seconds`), default 60 |
| `hang`                 | holds the request until the client gives up | |
| `stale`                | serves the body this exact request (path and query) got before the state last changed, with that body's ETag | |
| `slow`                 | waits, then answers normally | `Delay` (`delay_ms`), default 1s of real time |

`stale` stays armed, unused, until the request has an older body to serve, so
the usual order is: poll, change state, arm `stale`, poll (old body), poll (new
body). A client that sends the old ETag gets a 304 for the stale poll.

`hang` and `slow` are released when the test ends (`Start` does it) or on
`Shutdown`.

## The binary

```bash
cd auto-watch
go run ./internal/testutil/fakegithub/cmd/fakegithub --addr 127.0.0.1:8080 --repo octo/demo
```

| Flag           | Default          | |
|----------------|------------------|-|
| `--addr`       | `127.0.0.1:8080` | use `0.0.0.0:PORT` in a container, `:0` for any free port |
| `--clock`      | `real`           | `fixed` for the deterministic clock |
| `--rate-limit` | `5000`           | hourly quota |
| `--repo`       |                  | `OWNER/NAME` to create at start; repeatable |

It prints one JSON line on stdout when it is listening,
`{"addr":...,"url":...,"control":...}`, logs to stderr, and stops on SIGINT or
SIGTERM. The API and the control API share the port.

```bash
C=http://127.0.0.1:8080/_control
curl -s -X POST $C/repos/octo/demo/pulls -d '{"title":"Add x","head":"feature"}'
curl -s -X POST $C/repos/octo/demo/pulls/1/reviews -d '{"author":"rev","state":"approved"}'
curl -s -X POST $C/faults -d '{"kind":"secondary_rate_limit","route":"pulls.list","count":2,"status":429}'
curl -si 'http://127.0.0.1:8080/repos/octo/demo/pulls?state=all&sort=updated&direction=desc'
curl -s $C/requests
```

No harness scenario uses it yet; when one does, build it from this module in
the scenario's image and point the daemon's GitHub base URL at the service.

## Extending it

The layers, in the order a change usually touches them:

| File         | Holds |
|--------------|-------|
| `model.go`   | state types (`PR`, `Entry`), kinds, the clock, ids |
| `verbs.go`   | the verbs: how state changes |
| `render.go`  | state to GitHub-shaped JSON |
| `server.go`  | the route table, ETag, rate limit, pagination, recording |
| `faults.go`  | fault modes |
| `control.go` | the HTTP control API |

**Add a verb** (say "mark ready for review"):

1. If it needs a new timeline kind, add a `Kind...` constant in `model.go` and
   a case in `renderer.entry` in `render.go`, with field names copied from a
   real response (add a sample to `testdata/timeline.json`).
2. Write the method in `verbs.go` as one call to `s.change(...)`: validate
   first, then mutate and `s.append(...)` entries. `change` finds the PR,
   stamps the time and moves `updated_at`.
3. Add its route in `controlMux` in `control.go` (one line for a verb that only
   takes an actor).
4. Add a row to the table in `TestVerbs`, a line to `TestControlAPI`, and a row
   to the table above.

**Add an endpoint** (a read, or a write-back such as posting a comment):

1. Add a `Route...` constant and a row to `apiRoutes` in `server.go`: name,
   method, pattern, the `documentation_url` for its errors, handler.
2. Write the handler: it gets path parameters, the query and the request body,
   runs with the lock held, and returns a status and a value to marshal. A
   write handler should call the same unexported helpers the verbs use, so the
   state change is the same whoever makes it. ETag and 304 apply to GET 200s
   only; recording, faults and the rate limit apply to every route with no
   extra code.
3. Render through a struct in `render.go`, record a real response into
   `testdata/`, and extend `shapes` in `shape_test.go` so both shape tests
   cover it.

**Add a fault mode**: a `Fault...` constant, validation in `AddFault`, and its
effect in `serveAPI` (if it waits) or `respond` (if it shapes the response).

Webhooks, when they come, are the reverse direction: have `change` (the one
place every state change passes through) notify a delivery queue.

## Tests

```bash
cd auto-watch
go test -race ./internal/testutil/fakegithub/...
```
