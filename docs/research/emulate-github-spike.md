---
hash: "5d67f0cb"
id: "b2e541a8"
read_when: "deciding what GitHub service the Docker harness uses for auto watch workflow tests, extending the Go fake GitHub, or reconsidering emulate for webhooks"
summary: "Spike for bead auto-ygp: ten checks of vercel-labs/emulate 0.15.0 (GitHub service) against the live GitHub API for mistakenot/auto-stack. Verdict: do not adopt for workflow tests — no PR timeline, no ETag/304, PR head and updated_at do not follow pushes, no fault injection; webhooks and write-backs do work. Lists what our Go fake GitHub must grow instead."
title: "Tech Spike: vercel-labs/emulate as the Harness GitHub Service"
---

# Tech Spike: vercel-labs/emulate as the Harness GitHub Service

**Date:** 2026-12-20
**Bead:** auto-ygp (related: auto-g6c, the GitHub poller)
**Scope:** Can `emulate` (npm `emulate@0.15.0`, `--service github`) serve as the GitHub service in the Docker harness for workflow tests?
**Verdict:** NO-GO for now. Do not adopt; grow our Go fake GitHub by a small, listed set of endpoints. Reconsider emulate only if we build a webhook receiver.

## Context

The GitHub poller's own tests will use a Go fake GitHub we write ourselves. emulate was a candidate
for the broader behaviour a workflow test needs (a Run commenting on a PR, webhooks), so that our
fake would not have to grow to cover it. Everything known about emulate before this spike came from
search-result summaries. This spike ran the bead's ten checks against a local emulate and, read-only,
against the live API for `mistakenot/auto-stack`.

No product code was written and emulate was not added to the harness. The live repo was only read.

## Result per check

| # | Check | emulate 0.15.0 | Live GitHub | Result |
|---|-------|----------------|-------------|--------|
| 1 | `GET pulls?state=all&sort=updated&direction=desc` | Ordering, `per_page`/`page` and `Link` work. List items carry the full single-PR shape. Timestamps have milliseconds. | Same ordering and `Link` rels. List items lack `merged`, `mergeable`, `comments`, `commits` and others. Second precision. | PARTIAL |
| 2 | ETag / `If-None-Match` | No `ETag` header; conditional request returns 200. | `ETag` present; `If-None-Match` gives 304 and does not spend rate limit. | FAIL |
| 3 | `GET issues/{n}/timeline` on a PR | 404 for every PR (by design in its source). On a plain issue: only `opened`, `labeled`, `closed`. PR `updated_at` and `head.sha` do not follow a push. | `committed`, `commented`, `reviewed` (with state), `merged`, `closed` and more, stable across reads. | FAIL |
| 4 | PR reviews and review comments | Create and list both work. | Same shape for the fields compared. | PASS, with caveats |
| 5 | Write-backs: comment, label, request review | All three succeed and read back. | Not written to (read-only); read endpoints compared. | PASS, with caveats |
| 6 | Rate-limit headers and forced faults | `X-RateLimit-*` on every response. 403 only after 5,000 real requests on one token. No `Retry-After`, no 429, no 500, no hang. | Same four headers plus `X-RateLimit-Used`. | PARTIAL |
| 7 | GraphQL | None (`POST /graphql` is 404). | One query returns PR state, `updatedAt`, `reviewDecision` and `statusCheckRollup`. | FAIL |
| 8 | Check runs / commit status | Check runs and check suites: create and list by sha or branch. Commit statuses: 404 on create and read. | Check runs and combined status both present. | PARTIAL |
| 9 | Webhook delivery to a local URL | Works: signed deliveries for push, PR, comment, review, check run, merge. | Not tested (would need a write). | PASS, with caveats |
| 10 | Operations | Starts in about 0.5 s, runs with no network, seeds repos and users from a file, Apache-2.0. No HTTP reset for the GitHub service; PRs and issues cannot be seeded from a file. | n/a | PARTIAL |

Confidence is high for every row: each result is an observed response, and the three FAILs were
also confirmed by reading emulate's shipped source.

## Detailed findings

Commands below use `E=http://127.0.0.1:4001`, `R=/repos/author/demo`,
`G=repos/mistakenot/auto-stack`, and the seed in the appendix. Requests to emulate send
`Authorization: Bearer tok_author` unless stated.

### 1. PR list: ordering, pagination, shape

```bash
curl -s "$E$R/pulls?state=all&sort=updated&direction=desc&per_page=2" -D -
gh api -i "$G/pulls?state=all&sort=updated&direction=desc&per_page=2"
```

emulate, five PRs, after retitling PR 3:

```
{"number":3,"state":"open","updated_at":"2026-12-20T19:51:08.190Z"}
{"number":5,"state":"open","updated_at":"2026-12-20T19:51:06.878Z"}
{"number":4,"state":"open","updated_at":"2026-12-20T19:51:06.546Z"}
{"number":2,"state":"closed","updated_at":"2026-12-20T19:50:54.427Z"}
{"number":1,"state":"closed","updated_at":"2026-12-20T19:50:10.596Z"}
link: <http://127.0.0.1:4001/repos/author/demo/pulls?...&per_page=2&page=2>; rel="next", <...&page=3>; rel="last"
```

Live:

```
{"number":170,"state":"closed","updated_at":"2026-12-20T17:38:00Z"}
{"number":168,"state":"closed","updated_at":"2026-12-18T18:42:39Z"}
Link: <https://api.github.com/repositories/1202885054/pulls?...&per_page=2&page=2>; rel="next", <...&page=85>; rel="last"
```

- `direction=asc`, the default sort (created, newest first) and the default `state=open` all behave
  as on GitHub. Page 3 of 3 returns `first` and `prev` only, as GitHub does.
- **Shape differs in a way that hides bugs.** emulate's list items include `merged`, `mergeable`,
  `rebaseable`, `mergeable_state`, `merged_by`, `comments`, `review_comments`, `commits`,
  `additions`, `deletions`, `changed_files`, `maintainer_can_modify`. The live list has none of
  these (and has `active_lock_reason`, which emulate lacks). A poller that read `merged` from the
  list would pass against emulate and fail against GitHub.
- emulate timestamps carry milliseconds (`...08.190Z`); GitHub's are whole seconds.
- Live `Link` URLs use the `/repositories/{id}/` form, not `/repos/{owner}/{repo}/`. A client must
  follow the URL as given and not rebuild it.

### 2. Conditional requests

```bash
curl -si "$E$R/pulls?state=all"                      # no ETag header
curl -s -o /dev/null -w '%{http_code}\n' "$E$R/pulls?state=all" -H 'If-None-Match: "abc"'   # 200
gh api -i "$G/pulls?...&per_page=2"                  # Etag: "a5312a60..."
gh api -i "$G/pulls?...&per_page=2" -H 'If-None-Match: "a5312a60..."'   # HTTP/2.0 304
```

emulate sends no `ETag` and no `Last-Modified`; the strings `etag` and `if-none-match` do not occur
in its GitHub module. Live returns 304, and `X-RateLimit-Remaining` stayed at 4981 across the 200
and the 304, so the conditional request was free.

### 3. Timeline

```bash
./scenario.sh        # open PR, push, review, comment, label, request review, check run, merge; second PR closed
curl -s "$E$R/issues/1/timeline"        # 404
curl -s "$E$R/issues/1"                 # 404: a PR is not an issue in emulate
gh api "$G/issues/168/timeline?per_page=100"
```

emulate's handler serves `/timeline` and `/events` from the same function and rejects PRs:

```js
const issue = findIssueForRepo(gh, repo.id, issueNumber);
if (!issue || issue.is_pull_request) throw notFound();
```

On a plain issue that was opened, commented on, labelled and closed, the timeline was:

```
{"id":2,"event":"opened","created_at":"2026-12-20T19:51:08.295Z","actor":"author"}
{"id":3,"event":"labeled","created_at":"2026-12-20T19:51:08.319Z","actor":"author","label":"x"}
{"id":4,"event":"closed","created_at":"2026-12-20T19:51:08.330Z","actor":"author"}
```

The comment is missing, and `opened` is not an event GitHub's timeline has. The event names
emulate can record are: assigned, unassigned, labeled, unlabeled, milestoned, demilestoned, edited,
locked, unlocked, opened, closed, reopened. There is no committed, commented, reviewed or merged.

Live timeline for PR 168 (ids shortened):

```
{"event":"committed","sha":"f0417d0c","author_date":"2026-12-18T16:38:08Z"}
{"event":"commented","id":7846850261,"created_at":"2026-12-18T16:38:59Z"}
{"event":"reviewed","id":6414258368,"submitted_at":"2026-12-18T16:40:55Z","state":"commented"}
{"event":"committed","sha":"533da749", ...}
{"event":"merged","id":39884790405,"created_at":"2026-12-18T18:41:07Z"}
{"event":"closed","id":39884790650,"created_at":"2026-12-18T18:41:08Z"}
{"event":"head_ref_deleted","id":39884930351,"created_at":"2026-12-18T18:42:39Z"}
```

Two reads were byte-identical. Things our fake should copy: `committed` entries have a `sha` and no
`id` or `created_at`; `reviewed` uses `submitted_at` and a lower-case state; the PR's `updated_at`
(18:42:39Z) equals the last timeline entry.

**Does the PR's `updated_at` move in emulate?** Only for some actions:

| Action on the PR | `updated_at` moved |
|------------------|--------------------|
| Push a commit to the head branch (contents API, or git-data commit + `PATCH git/refs`) | no |
| Review with no inline comments (`APPROVE`) | no |
| Review with an inline comment, or a standalone review comment | yes |
| Issue comment | no |
| Add a label, request a reviewer, retitle | yes |
| Create a check run on the head commit | no |
| Merge, close | yes |

**The PR does not track its branch.** After a second commit to the head branch, `GET pulls/{n}`
still reports the first commit as `head.sha`, `pulls/{n}/commits` omits the new commit, and merging
merges the stale head: the file added by the second commit was not on `main` afterwards (404).
A `push` webhook fires, but no `pull_request` `synchronize`.

This is the finding that rules emulate out for the poller: sorting by `updated` would never surface
a push, a plain review or a comment, and there is no timeline to read once a PR is found.

### 4. Reviews and review comments

```bash
curl -s -X POST "$E$R/pulls/2/reviews" -H 'Authorization: Bearer tok_reviewer' \
  -d '{"event":"REQUEST_CHANGES","body":"please fix","comments":[{"path":"c.txt","position":1,"body":"inline nit"}]}'
curl -s "$E$R/pulls/1/reviews"; curl -s "$E$R/pulls/1/comments"
gh api "$G/pulls/157/reviews"; gh api "$G/pulls/157/comments"
```

Create and list work; `state`, `submitted_at`, `commit_id`, `user`, `pull_request_review_id`,
`path` and `position` are all present, as on live. Caveats:

- Inline comments in a review must use `position`; the current `line` form gets 422.
- **A rejected review is still stored.** The 422 request above (sent with `line`) left a
  `CHANGES_REQUESTED` review on the PR, visible in the list. Validation runs after the insert.
- Ids are small integers (1, 2, 3) and node ids use the legacy `MDpQdWxs...` form; live ids are
  ten-digit and node ids are `PRR_...`.

### 5. Write-backs a Run would make

```bash
curl -s -X POST "$E$R/issues/1/comments" -d '{"body":"a Run says hello"}'            # 201
curl -s -X POST "$E$R/issues/1/labels" -d '{"labels":["needs-review"]}'              # 200
curl -s -X POST "$E$R/pulls/1/requested_reviewers" -d '{"reviewers":["reviewer"]}'   # 200
```

All three succeed and read back through `issues/1/comments`, `issues/1/labels` and the PR's
`requested_reviewers` field. Caveats:

- `GET pulls/{n}/requested_reviewers` is 404 (live returns `{"users":[],"teams":[]}`).
- The PR's `comments` count stays 0 after an issue comment.
- **Auth is permissive by default.** A write with an unknown token returned 201 and was recorded as
  the seeded user `author`; reads need no token. A Run using the wrong token would pass. Setting
  `github.strict_scopes: true` in the seed is documented to reject unknown tokens (not tested).

### 6. Rate limits and fault injection

```bash
node burn.mjs     # loops GET /zen with a throwaway token until the status is not 200
```

```
requests until limited: 5000 in 3097 ms
status 403
x-ratelimit-limit: 5000
x-ratelimit-remaining: 0
x-ratelimit-reset: 1797799940
x-ratelimit-resource: core
{"message":"API rate limit exceeded","documentation_url":"https://emulate.dev/github"}
```

- The counter is per token, fixed at 5,000 an hour, held in memory, and not configurable. From
  the source it lives outside the resettable store, so a state reset should not clear it (not
  tested). The only way to reach the 403 is to make 5,000 requests.
- No `Retry-After`, no 429 (secondary limit), no `X-RateLimit-Used`.
- `GET /rate_limit` returns a constant `remaining: 4999` that disagrees with the headers.
- There is no way to force a 500, a slow response or a hang. Timing controls exist only in
  emulate's AI service.

Fault injection therefore stays with our Go fake, as already planned.

### 7. GraphQL

```bash
curl -s -X POST "$E/graphql" -d '{"query":"{ viewer { login } }"}'     # 404
gh api graphql -f query='query{repository(owner:"mistakenot",name:"auto-stack"){pullRequest(number:168){
  state updatedAt reviewDecision commits(last:1){nodes{commit{oid statusCheckRollup{state}}}}}}}'
```

emulate's GitHub service has no GraphQL route (the only `/graphql` in the package belongs to its
Linear service). Live answers the PR-state-plus-CI-rollup query in one call:
`{"state":"MERGED","updatedAt":"2026-12-18T18:42:39Z","reviewDecision":null,...,"statusCheckRollup":{"state":"SUCCESS"}}`.

### 8. Check runs and commit status

```bash
curl -s -X POST "$E$R/check-runs" -d '{"name":"ci","head_sha":"<sha>","status":"completed","conclusion":"success"}'  # 201
curl -s "$E$R/commits/<sha>/check-runs"      # total_count 1; also works with a branch name
curl -s "$E$R/commits/<sha>/check-suites"    # total_count 1, conclusion success
curl -s -X POST "$E$R/statuses/<sha>" -d '{"state":"success","context":"ci/legacy"}'   # 404
curl -s "$E$R/commits/<sha>/status"          # 404
```

Check runs are well covered (create, update, list by ref, suites, pagination). A check run created
with a user token has `app: null`; live shows `app.slug: "github-actions"`. The commit-status API
is absent, although PR payloads advertise a `statuses_url`. Live returned
`{"state":"pending","total_count":0}` for combined status on PR 168's head, so this repo's CI
signal is check runs only.

### 9. Webhooks

```bash
node hooksink.mjs &     # listens on 127.0.0.1:4999, logs one line per delivery
curl -s -X POST "$E$R/hooks" -d '{"name":"web","active":true,"events":["*"],
  "config":{"url":"http://127.0.0.1:4999/hook","content_type":"json","secret":"s3cret"}}'
```

Deliveries received while driving one PR through its life:

```
create                 (branch created)
push                   (first commit)
pull_request           opened
push                   (second commit)
issue_comment          created
issues                 labeled
pull_request_review    submitted
pull_request           review_requested
check_run              created
pull_request           closed        (the merge)
```

Every delivery carried `X-Hub-Signature-256`, arrived within milliseconds, and is listed at
`GET hooks/{id}/deliveries` with status and duration. This is emulate's strongest area. Caveats:

- A label added to a PR is delivered as `issues` / `labeled`; GitHub sends `pull_request` / `labeled`.
- No `pull_request` / `synchronize` on a push to the head branch.
- `X-GitHub-Delivery` is a counter (`1`, `2`, ...) and the user agent is `node`, not `GitHub-Hookshot/...`.
- A check run created already completed is delivered as `created` only.

### 10. Operations

| Question | Finding |
|----------|---------|
| Start time | 558 ms from `npx emulate start` to first 200; 52 ms in-process with `createEmulator` |
| Reset between tests | In-process `reset()` took 0.7 ms and replays the seed. **No HTTP reset for the GitHub service**: `POST /_emulate/reset` is 404 (that route exists only for custom emulators). From outside the process the only reset is a restart. |
| Seeding from a file | `--seed file.yaml` seeds tokens, users, orgs, repos (with an initial commit), GitHub Apps and OAuth apps. PRs, issues, comments and reviews cannot be seeded; they must be created through the API after start. |
| No network | Ran under `docker run --network none`; ready in 426 ms, reads and writes worked. |
| Image size | No official image. `node:22-alpine` (240 MB) plus `npm install emulate` gave 258 MB. The package is 13 MB installed with three small runtime dependencies. Memory at idle: 22 MiB. |
| Licence | Apache-2.0 |
| Release cadence | 25 npm versions since 2026-03-19; twelve between 2026-08-17 and 2026-11-26, about one every nine days. Still 0.x. Latest is 0.15.0 (2026-11-26). The repo had a push on the day of the spike, 2,162 stars and 95 open issues and PRs. |
| Port | With `--service github` alone it binds the base port, 4000, not 4001. Pass `--port`. |
| Binding | Listens on 127.0.0.1 by default; containers need `--host 0.0.0.0`. Advertised URLs say `localhost:<port>` unless `--base-url` is set. |
| Persistence | In memory only by default. |
| Git transport | None: `info/refs` on the advertised `clone_url` is 404. A Run cannot `git push` to it. |

## Surprises and secondary findings

- A PR's head is fixed at the commit it was opened with. This breaks more than the timeline: merge
  results, `pulls/{n}/commits` and check-run lookups by PR head are all wrong after a push.
- A request that fails validation can still write (the rejected review).
- Unknown tokens can write, attributed to a seeded user.
- emulate has no git server, so a workflow test in which a Run pushes a branch would need the
  harness's existing git server as well, with nothing keeping the two in step.
- Live GitHub's PR list is thinner than the single-PR response. Our fake should mirror that so the
  poller cannot depend on fields the list does not have.

## Risks

- **False confidence.** emulate answers 200/201 for most calls, so a test against it passes where
  the real API would behave differently (stale head, missing list fields, permissive auth).
- **Two sources of truth.** Using emulate for write-backs while the poller reads our fake means a
  comment written by a Run never appears in what the poller sees, so no test can close the loop.
- **Churn.** A 0.x release roughly every nine days; pinning is required, and behaviour we rely on
  may change.

## Recommendation

**Do not adopt emulate now.** Of the bead's three options:

- *Adopt as the harness GitHub service for workflow tests*: ruled out. A workflow test starts with
  the poller noticing a change, and emulate offers no PR timeline, no ETag, an `updated_at` that
  ignores pushes, plain reviews and comments, and a PR head that never moves.
- *Adopt for write-backs and webhooks only*: works technically, but the write-backs are three
  endpoints, and splitting state across two services stops a test from checking that the poller
  sees what a Run wrote. We have no webhook receiver planned, so the webhook strength buys nothing yet.
- *Do not adopt; grow the fake*: recommended.

What the Go fake must grow beyond the poller's needs, in order:

1. `POST issues/{n}/comments`, `POST issues/{n}/labels`, `POST pulls/{n}/requested_reviewers`.
   Each appends the matching timeline entry (`commented`, `labeled`, `review_requested`) and moves
   the PR's `updated_at`, so a later poll sees the Run's own write.
2. `POST pulls/{n}/reviews` and `GET pulls/{n}/reviews`, if a Run is to leave reviews.
3. `GET commits/{ref}/check-runs` with a control verb to set a check's result, if Triggers are to
   react to CI. Commit statuses are not needed for this repo.
4. Token checking: unknown token gives 401, so a misconfigured Run fails in the test.
5. GraphQL only if the poller adopts the single-query form; nothing to build until then.

Details to copy from the live responses recorded above: whole-second timestamps; `ETag` with a 304
that costs no rate limit; the thin PR list shape; `committed` entries keyed by `sha` with no `id`;
lower-case review state in the timeline; `Link` URLs in `/repositories/{id}/` form.

**Revisit emulate if** we decide to build a webhook receiver. It would then be a ready source of
signed deliveries, used in-process or as a container, with the caveats in check 9.

## Questions met during the run, and the choice made

1. *The bead was not in this worktree (its commit is on local `main`, unpushed).* Read it read-only
   from the primary checkout, as then instructed. The bead is not updated from this branch;
   **auto-ygp should be closed when this lands.**
2. *The tech-spike skill asks for the assumptions and plan to be confirmed, and for the report at
   `SPIKE-REPORT.md` in the repo root.* The bead's ten checks were taken as the confirmed plan and
   the report was written here, as the task said.
3. *"Pushing a commit" has no git transport in emulate.* Used the contents API and, separately, a
   git-data commit plus `PATCH git/refs`. Both gave the same stale-head result.
4. *Live write-backs and webhooks cannot be checked without writing to the repo.* Left untested;
   only the read endpoints were compared.
5. *There is no official container image.* Built a throwaway `node:22-alpine` image for the
   no-network and size checks, then removed it.
6. *Forcing the rate limit needs 5,000 requests.* Ran it against the local emulate with a throwaway
   token so the scenario token was unaffected.
7. *Option two or option three?* Chose three, for the reasons in the recommendation. If a webhook
   receiver is planned soon, option two becomes the better answer.

## Appendix: reproduction

Work lives in `.tmp/experiments/emulate-github/` (git-ignored). Needs Node 22, `curl`, `jq`, `gh`
(authenticated, read access to `mistakenot/auto-stack`) and Docker for check 10.

```bash
mkdir -p .tmp/experiments/emulate-github && cd .tmp/experiments/emulate-github
npm init -y && npm install emulate@0.15.0
cat > seed.yaml <<'EOF'
tokens:
  tok_author:   { login: author,   scopes: [repo, user, admin:repo_hook] }
  tok_reviewer: { login: reviewer, scopes: [repo, user] }
github:
  users:
    - { login: author, name: Author }
    - { login: reviewer, name: Reviewer }
  repos:
    - { owner: author, name: demo, description: spike repo, auto_init: true }
EOF
npx emulate start --service github --port 4001 --seed seed.yaml &
E=http://127.0.0.1:4001; R=/repos/author/demo; A='Authorization: Bearer tok_author'; J='Content-Type: application/json'

# One PR through its life (checks 3, 4, 5, 8)
MAIN=$(curl -s $E$R/git/ref/heads/main | jq -r .object.sha)
curl -s -X POST $E$R/git/refs -H "$A" -H "$J" -d "{\"ref\":\"refs/heads/feat-1\",\"sha\":\"$MAIN\"}"
curl -s -X PUT  $E$R/contents/a.txt -H "$A" -H "$J" -d '{"message":"add a","content":"b25l","branch":"feat-1"}'
curl -s -X POST $E$R/pulls -H "$A" -H "$J" -d '{"title":"PR one","head":"feat-1","base":"main"}'
curl -s -X PUT  $E$R/contents/b.txt -H "$A" -H "$J" -d '{"message":"add b","content":"dHdv","branch":"feat-1"}'
curl -s $E$R/pulls/1 | jq '{updated_at, head: .head.sha}'          # unchanged by the push
curl -s -X POST $E$R/pulls/1/reviews -H 'Authorization: Bearer tok_reviewer' -H "$J" -d '{"event":"APPROVE","body":"lgtm"}'
curl -s -X POST $E$R/issues/1/comments -H "$A" -H "$J" -d '{"body":"a Run says hello"}'
curl -s -X POST $E$R/issues/1/labels -H "$A" -H "$J" -d '{"labels":["needs-review"]}'
curl -s -X POST $E$R/pulls/1/requested_reviewers -H "$A" -H "$J" -d '{"reviewers":["reviewer"]}'
curl -s -X PUT  $E$R/pulls/1/merge -H "$A" -H "$J" -d '{"merge_method":"squash"}'
curl -s -o /dev/null -w '%{http_code}\n' $E$R/issues/1/timeline    # 404
curl -s -o /dev/null -w '%{http_code}\n' "$E$R/contents/b.txt?ref=main"   # 404: stale head was merged

# Live side, read-only
G=repos/mistakenot/auto-stack
gh api -i "$G/pulls?state=all&sort=updated&direction=desc&per_page=2"
gh api "$G/issues/168/timeline?per_page=100"
gh api "$G/pulls/157/reviews"; gh api "$G/pulls/157/comments"
gh api "$G/commits/$(gh api $G/pulls/168 --jq .head.sha)/check-runs"

# In-process reset (check 10)
node -e "import('emulate').then(async m=>{const g=await m.createEmulator({service:'github',port:4011});await g.reset();await g.close()})"

# No-network container (check 10)
printf 'FROM node:22-alpine\nWORKDIR /app\nRUN npm install --omit=dev emulate@0.15.0\nCOPY seed.yaml .\nCMD ["node_modules/.bin/emulate","start","--service","github","--port","4001","--host","0.0.0.0","--seed","seed.yaml"]\n' > Dockerfile
docker build -t spike-emulate-github . && docker run -d --rm --name spike-emu --network none spike-emulate-github
docker exec spike-emu wget -q -O - http://127.0.0.1:4001/repos/author/demo
```

The spike's own scripts (`scenario.sh`, `burn.mjs`, `hooksink.mjs`, `reset.mjs`) and every recorded
response (`out/` for emulate, `live/` for GitHub) are in the same directory on the Host that ran it.
