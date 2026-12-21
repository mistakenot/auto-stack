---
hash: "6c2c0887"
id: "c658d226"
read_when: "adding support for a new coding agent to auto etl, auto search, hooks, locks or auto watch, or re-capturing an agent's behaviour after it is upgraded"
summary: "End-to-end guide for bringing a new coding agent harness (Codex, OpenCode, Pi, or any other) to parity across auto-stack: research the agent, write a reference, build scrubbed fixtures, then ingest its Sessions, make them searchable, integrate hooks and locks, and run it under auto watch, with the tests each seam needs."
title: "How to Onboard a New Coding Agent"
---

# How to Onboard a New Coding Agent

This guide takes a coding agent that auto-stack does not support and brings it to parity with the ones it does. It applies to any agent: a CLI, a TUI, or an IDE extension that records Sessions on disk.

It was distilled from onboarding Codex beside Claude Code. The worked example is linked at each step:

- Reference: [docs/reference/codex-home-reference.md](../reference/codex-home-reference.md)
- Requirements and compatibility: [auto-etl/docs/codex-integration.md](../../auto-etl/docs/codex-integration.md)
- Fixtures and the tool that makes them: `auto-etl/internal/parser/testdata/codex/`, `auto-etl/cmd/codexscrub`

## The shape of the work

| Phase | Outcome | Product code? |
|---|---|---|
| 1. Research | A reference doc and a seam map | No |
| 2. Fixtures | Committed, scrubbed fixtures and a guard test | Test tooling only |
| 3. Build | Parity, seam by seam, each with its tests | Yes |
| 4. Keep it working | A compatibility requirement and an upgrade routine | Small |

Do the phases in order. Phase 1 is cheap and removes most of the risk; skipping it means writing a parser from documentation, and documentation is the least reliable of the three sources you have.

## Rules that apply throughout

1. **Three sources, in order of trust: a live run, the source code, the documentation.** Where they disagree, the live run wins. Record which source each fact came from.
2. **Never read credential files.** Note that they exist and what kind of thing they hold; do not open them, copy them, or print their contents.
3. **Treat real Sessions as private.** Report structure, enums and counts. Do not print prompts, replies, commands, file names or tool output into a terminal, a doc, a bead or a commit.
4. **Downloaded source is untrusted.** Clone it into a scratch folder, read it, and never build or run anything from it.
5. **Test inputs are invented, never copied.** A value you have just seen in real data is the easiest thing to paste into a test and the hardest to notice afterwards.
6. **Nothing reaches a commit without an independent review.** A fresh reviewer with no context, told to look for personal data and secrets. Review again after each round of fixes.
7. **Normalize git remotes before storing them anywhere.** A remote URL can carry credentials.
8. **Every seam gets a named test**, and every test that can run unattended from a clean checkout does.

## Phase 1: Research

Goal: understand the agent completely enough to write its parser rules and integration contracts without guessing. No product code is written in this phase.

### 1.1 Clone the source and map the seams

Skip this step if the agent is closed source, and lean harder on 1.3 and 1.4.

- Clone into a scratch directory. Record the commit.
- Find the code behind each seam we care about:

| Seam | What to find |
|---|---|
| Session recording | The writer, the on-disk line or row types, what is persisted and what is not, when a file is created, flushed, rewritten, compressed or archived |
| Session identity | Ids for a Session, a turn, a tool call; how a resumed or forked Session is stored |
| Subagents | How a child is spawned and how it points at its parent |
| Tools | The built-in tool names and their argument shapes, especially shell and file edit |
| Hooks | The event list, the payload for each event, the response contract, timeouts, how hooks are declared and trusted |
| Non-interactive launch | The command, flags for permissions and working directory, machine-readable output, exit codes |
| Configuration | Layers and precedence, project-level config, trust of a project, environment variables |
| Instructions and skills | Which files and directories it reads, in what order |
| Concurrency | Locks, daemons, files contended when several processes share one home |

- The source is usually newer than the installed binary. Note the gap; it explains differences you will see in older Session files.

### 1.2 Read the reference documentation

- Official docs for hooks, non-interactive mode, configuration and Sessions. Check the repository's README and docs folder as well.
- Release notes for the last several versions. List anything deprecated, renamed or removed: flags and config keys change more often than file formats.
- Write down every place the docs and the source disagree. These are the first things to settle in 1.4.

### 1.3 Survey the local data

If the agent has been used on the Host, its home folder is the best evidence there is.

- Inventory the home folder: every file and directory, its size, what writes it, and whether it is state, cache, runtime or secret.
- Identify the source of truth for Sessions, and which stores are only an index, a projection or a cache of it.
- Take aggregate statistics over every Session file, not a sample: line or record types, payload types, tool names, the agent versions that wrote them, how many are Subagents, how many were interrupted.
- Group by the version that wrote each file and look for types that appear or disappear. This is how format generations are found; documentation rarely mentions them.
- Open databases read-only. They may be in use by a running process.

### 1.4 Install the agent and run probes

Ask for the agent to be installed and signed in on the Host. Then run a small number of real, cheap runs in a scratch repository, each with a hook that writes every payload it receives to a file.

| Probe | What it settles |
|---|---|
| Edit a file, run a command, reply | The launch command; payloads for a shell call and an edit; how the Session file records the same actions |
| A hook denies the edit | Whether our deny response is honoured, what the model is told, the exit code |
| Spawn a Subagent | Payloads inside the child; how child and parent are identified |
| A run that fails | Exit code and error events (an expired login, a bad model name) |
| Launch from inside another agent | What environment the agent and its hooks inherit |
| Resume a Session | Whether the file is appended, rewritten or replaced |

Record for each probe:

- the exact command, including how stdin was handled (some agents wait on stdin when it is not a terminal);
- how the caller learns the Session id, and whether it can choose it;
- the path of the Session file and whether it is derivable from the id;
- hook payload field names, with identifying values redacted;
- what environment variables the agent's hooks and tool subprocesses see (names only).

Probes leave real Session files in the agent's home. Say so when reporting.

### 1.5 Answer the fixed questions

Every agent differs on these, and each difference changes the design. Answer all of them before writing the reference; anything unanswered goes in a "not verified" list.

| # | Question | Why it matters |
|---|---|---|
| 1 | Where do Sessions live, and how are files laid out? | Discovery |
| 2 | One file per Session, or a database? | Whether a file parser is possible at all |
| 3 | Does a Session's record only grow, or can it be rewritten, compressed or moved? | Re-ingest rules; Message identity |
| 4 | Is there more than one format generation? | The parser must read all of them |
| 5 | How does a Subagent link to its parent? | Session hierarchy |
| 6 | What does a shell call look like, and where is its exit code? | `bash_command`, failure signals |
| 7 | What does a file edit look like, and how are paths recovered? | File paths, `doc.changed`, lock matching |
| 8 | Can tool calls be nested inside another call (a script, a batch)? | Calls hidden from a naive parser |
| 9 | How are tokens reported: per message, per response, cumulative? | Never summing a cumulative total |
| 10 | Is reasoning readable? | Whether thinking content exists |
| 11 | Which content in the user role was not typed by a person, and how is it recognised? | First intent, user-message counts |
| 12 | Can the caller choose the Session id at launch? | Linking a Run to its Session |
| 13 | Which hook events exist, and what are their names? | Hook installation |
| 14 | How does a hook block a tool call? | Lock enforcement |
| 15 | How are hooks trusted, and what silently disables them? | Hooks that stop firing after an edit |
| 16 | What identifies the Session and the Subagent in a hook payload? | Mail handles, hook-to-Session joins |
| 17 | Where does it read instructions and skills? | `auto skill` targets, agent files |
| 18 | What must never be read or copied? | Safety |
| 19 | What is stable enough to depend on, and what is internal? | How brittle each integration is |

### 1.6 Write the reference doc

One document under `docs/reference/`, named for the agent. It is a reference, not a plan.

Include:

- **Capture details**: date, installed version, source commit, the range of versions that wrote the Sessions examined, and how to read the doc (what was observed, what came from source, what was confirmed live).
- **Layout**: every path in the home folder, its purpose, and whether to ingest it, orchestrate around it, or ignore it.
- **Session format**: location, lifecycle, envelope, each record type with its fields, tools, the edit format, injected content, format generations, ids.
- **Parser rules**: a numbered list precise enough to implement from.
- **Other stores**: what each holds, and what exists only there.
- **Configuration, instructions and skills.**
- **Hooks**: declaration, events, trust, payloads, response, environment.
- **Non-interactive launch**: the command, flags, Session id, exit codes.
- **Concurrency.**
- **What to ingest**, ranked.
- **Stability** per surface.
- **Upgrade notes** for the versions between the installed one and the latest.
- **Not verified.**

Leave out everything specific to the person or the Host: paths, usernames, project and repository names, ids, configuration values, model names from local config, account and plan details, login state, and usage numbers such as file counts and folder sizes. Proportions ("most lines are of type X") are fine; totals are not.

### 1.7 Independent review

Before the doc, or anything else from this phase, is committed: start a fresh reviewer with no context. Tell it to derive the person's identifiers from the environment itself, search for them, and read every added line. Fix what it finds, then review again; the second pass reads what the first pass changed.

### 1.8 Map our seams

For each tool, find every place that assumes a particular agent and class it:

| Class | Meaning |
|---|---|
| A | Hard-coded to another agent; needs new code |
| B | Parameterised by agent, but this agent is not implemented or only partly |
| C | Agent-neutral; works once the data is in the canonical format |
| D | Unclear; needs a check |

Cover the data path (`auto etl`, `auto search`, `auto reflect`, `auto ui`) and the integration path (`auto hooks`, locks, `auto mail`, `auto watch`, `auto skill`, and the tools that write agent files). Give file and line evidence. The class A and B rows become the beads.

### Phase 1 exit

- The reference doc is committed.
- All nineteen questions are answered or listed as not verified.
- The seam map exists, with evidence.
- A compatibility requirement is written (see Phase 4).

## Phase 2: Fixtures

Goal: test data that is real in structure, safe to commit, and enough for an agent to work on the parser unattended.

### 2.1 Two kinds of test data

| Kind | Where | Purpose |
|---|---|---|
| Scrubbed fixtures | Committed under the parser's `testdata/` | Tests that run from a clean checkout |
| Real Sessions | A gitignored folder under the tool's `.tmp/` | Wider coverage on a Host that has them; tests skip when absent |

Hand-written fixtures alone are not enough for an agent with more than one format generation or nested tool calls: they only encode what you already believe. Keep one hand-written file for cases a scrubber cannot carry: a fake credential in a git remote, a torn line, unknown record types, a null where a value is expected.

Note that `**/testdata/` is ignored repo-wide. A new fixtures folder needs its own un-ignore lines, or tests pass locally and fail elsewhere.

### 2.2 Write a scrubber

An allowlist tool that turns a real Session file into a fixture. Design it so that an unknown field is scrubbed by default.

- **Keep** a string only when its key is on a keep list and its value is a known protocol enum value. "Any short token" is not safe: a hostname, a branch name and a 40-character token all fit.
- **Tool arguments, tool output and tool results are data.** Inside them keep only the agent's own argument keys and a few numbers (exit code, durations). Rename every other key; zero every other number.
- **Scrub keys as well as values.** Ids appear as object keys inside output.
- **Remap ids consistently** so calls still join to outputs and a Subagent still points at its parent. Give each fixture its own id range so loading several together never merges two Sessions.
- **Map paths** to placeholders, with one placeholder per file whether it was written relative or absolute. Keep only a short list of file extensions.
- **Map each distinct command** to one placeholder, and keep the fact that a command made a commit if Sessions are linked to commits by it.
- **Shift timestamps** by one constant per fixture, so order and durations stay real and dates do not.
- **Replace** model names, git remote, branch and commit hash, and zero account-level values (plan, usage, credit and limit fields).
- **Rebuild** nested scripts as the same sequence of tool calls rather than trying to scrub their text.
- **Make the output deterministic**: the same input gives byte-identical output.

Give the scrubber unit tests for each guarantee, using invented inputs.

### 2.3 Choose the fixtures

Pick the smallest real files that each exercise one thing. Cover at least:

- every format generation;
- shell calls with exit codes, and a failed command;
- file edits, including a multi-file edit and a rename if the format has them;
- nested tool calls, if the agent has them;
- a parent and a Subagent;
- an interrupted turn;
- a resumed Session;
- token usage in each form the agent reports it;
- injected content beside a real prompt.

Write a README in the fixtures folder: what each fixture exercises, what still joins after scrubbing, what does not survive, and how to add one.

### 2.4 Guard and verify

- A guard test over the committed fixtures that fails on anything that looks real: a non-placeholder id, a URL outside `example.invalid`, a home or temp path, an email address, a credential pattern, a long opaque string, a date outside the fixture window.
- Before committing, list every distinct string, key and varying number that survived, including strings that are themselves JSON, and read the list.
- Check that the joins survived: calls pair with outputs, the child names its parent, a patch names the same file as its result, no Session id repeats across fixtures.
- Independent review, as in 1.7. Cross-check the fixtures against the real values in the source Sessions.

### Phase 2 exit

- Fixtures, scrubber, scrubber tests, guard test and README are committed.
- Real Sessions are in the gitignored folder.
- An independent review has passed on the committed state.

## Phase 3: Build

Work in the order below. It goes from the most used layer to the least, and from read-only work to work that changes live behaviour.

### 3.1 Ingest Sessions: `auto etl`

| Step | What | Tests |
|---|---|---|
| Discovery | Carry the agent through the pipeline; find the agent's Session files; an `--agent` filter | Existing agents' output is byte-identical; each file found once; another agent's tree is never scanned as this one's |
| Reader | One Session file in, typed records out; every generation; unknown and torn records skipped and counted | Exact record counts per fixture; a fuzz test; zero failed files over the real corpus |
| Mapping | Records to canonical Sessions and Messages | Golden rows for one fixture per generation; targeted assertions for the rest |
| Unattended e2e | Build the binary, run it over the committed fixtures with another agent's Sessions alongside, read the output back | Counts checked against an independent count from the raw files; idempotent; `--full` rebuilds to the same result; no fake credential in any output |
| Real-corpus e2e | An independent counter over raw files; the pipeline's output compared with it | Runs only where real Sessions exist; a mismatch names the file and the rule |
| Sessions over time | Resume, live file, compress, archive, delete, rewrite | One named test per case |

Guidance:

- **Share the canonical model, the writer, transcripts and first-intent.** How the mapping gets there is a judgement: extend the shared intermediate with explicit optional fields, or write a separate transform for the agent. A separate stack is fine when sharing would distort either side, provided it is tested to the same depth. Never fake another agent's structures to reuse its code path.
- **Keep the reader separate from the mapping.** Each can then be tested alone, and the reader is reusable.
- **One Session per recorded thread**, identified by the agent's own id.
- **Store tool names as the agent names them.** Grouping into classes belongs to `auto search`.
- **Decide the re-ingest rule early.** If Message ids are positional and the agent can rewrite a Session, an upsert leaves a stale tail: for a Session present in a run's input, replace its stored Messages with the parsed set.
- **Document** the field mapping and the canonical columns left empty for this agent.

### 3.2 Make Sessions readable: `auto search`, `auto reflect`

- Add the agent's tools to the tool-class mapping: dispatch, shell, file, plan, question. Replace any scattered tool-name checks with the mapping.
- Check Session rendering, the HTML view and Outline Segments against a Session with a Subagent.
- Check the miner's signals: the question tool, the error signal, and that injected content is not counted as user corrections.
- Tests: index the etl output built from the fixtures; golden Outline and HTML; other agents' goldens unchanged.

### 3.3 Integrate with a running agent: hooks, locks, mail

- **Install**: write the agent's hook declarations with its own event names. Tell the user what makes hooks run (project trust, per-handler approval) and what silently disables them.
- **Fire**: accept the agent's payloads. Extract file paths from its edit tool; one shared extractor serves the hook normalizer, etl and the lock evaluator.
- **Locks**: treat the agent's edit tool as an edit, match every path it touches, and return a deny the agent honours. Make `doctor` report honestly what is and is not enforced.
- **Mail**: confirm the payload identifies the Subagent and its supervisor.
- **Session detection**: prefer the payload's Session id and the `--agent` flag over environment variables, since an agent launched from inside another inherits its environment.
- Tests: unit tests with the payload shapes captured in 1.4; the existing harness scenarios (`event-flow`, `lock-flow`, `mail-flow`) run with this agent's payloads beside the others.

### 3.4 Run it: `auto watch`

- A TaskDef type for the agent: validation, the launch command, permission flags, the worktree rule, a `doctor` check, a CLI flag.
- The Run-to-Session link. If the caller cannot choose the Session id, read it from the agent's output after start and record it on the Run.
- A stub binary for tests with the failure modes the existing stub has (succeed, fail, hang, die silently, slow), emitting whatever the daemon reads to learn the Session id.
- Tests: the Go e2e suite with the stub; the `watch-flow` harness scenario with the agent as a parameter.

### 3.5 Skills and agent files

Confirm where the agent reads skills and project instructions, and that `auto skill` renders to a directory it reads and the agent-file writers (`auto doc`, `auto plan`, `auto artifact`, `auto env`) write a file it reads. This is usually already true; check it rather than assume it.

### Phase 3 exit, per seam

A seam is done when its tests pass from a clean checkout, the other agents' behaviour is unchanged, and the docs say what is supported and what is not.

## Phase 4: Keep it working

### 4.1 Compatibility requirement

Write this down before building, in the agent's requirements doc:

- Every format generation ever written stays readable; the generation is detected per file, never from the installed version.
- Unknown record types, payload types and fields are skipped without failing.
- Ingest never depends on the agent migrating its own files, and never modifies a source file.
- A Session keeps its identity if its file is rewritten, compressed or archived.
- Optional stores degrade to file-only output when missing, renamed or newer.
- Hook handling accepts older and newer payload shapes.
- A launch uses only flags present on both sides of an upgrade; where behaviour must differ, branch on the reported version and say so in `doctor`.
- A consumer of the agent's event stream tolerates unknown event types.

### 4.2 On upgrade

- Read the release notes between the old and new versions for the seams in 1.1.
- Re-run the probes from 1.4 against the new version.
- Confirm one hook still fires: trust mechanisms are the most likely thing to break silently.
- Add a fixture for any new format generation; never replace an old one.
- Update the reference doc's capture details and upgrade notes.

## Planning the work as beads

One epic per agent, with children in the build order above. For each bead:

- state the facts it depends on and where they were confirmed (reference section, live check);
- name the tests that prove it, with expected values where a fixture makes them knowable;
- point at the reference, the compatibility requirement and the fixtures;
- repeat the safety rules that apply: no real Session content, invented test inputs, normalized remotes.

Mark dependencies so that discovery and the reader can run in parallel, the mapping waits on both, and each e2e waits on the mapping. Integration seams that reverse an earlier recorded decision say so and ask for confirmation before starting.

## Pitfalls met in practice

| Pitfall | What happened | Guard |
|---|---|---|
| Trusting the old spec | An existing spec said the agent had no token counts and no Subagents; both were wrong | Survey real data (1.3) before believing any document |
| An event feed that looks complete | A documented activity feed was days stale | Confirm freshness against a second source |
| Counting Messages twice | The same message appeared as a conversation item and as an event | Decide one source for Messages and ignore the duplicates |
| Summing cumulative totals | Token totals were running totals per thread | Question 9 |
| Tool calls hidden in a script | One recorded call contained an edit and a command; hooks saw both, the Session file saw one | Question 8; compare hook payloads with the Session file for the same run |
| Hooks that silently stop | Trust was a hash of the handler; any edit disabled it | Question 15; a `doctor` note |
| Environment inheritance | An agent launched from another saw the other's Session variable | Probe from inside another agent |
| Real values in tests | A real id, then a real plan name, were pasted in as test inputs | Rule 5; independent review |
| Ids as object keys | The scrubber cleaned values and left real ids as keys | Scrub keys; enumerate keys before committing |
| Joins broken by scrubbing | Fixtures shared Session ids; one file got two placeholder names | Verify joins after scrubbing (2.4) |
| A credential in a cached remote | A raw remote URL was stored in a readable settings file | Rule 7 |
| Printing private data while checking | A config file was dumped to the terminal during a lookup | Filter output before printing; never cat a settings or credential file |
| Each review reviewed a stale version | Fixes after a review were not themselves reviewed | Review again after fixes |

## Checklist

**Research**
- [ ] Source cloned and seams located, or noted as closed source
- [ ] Docs and release notes read; disagreements listed
- [ ] Home folder inventoried; Session files surveyed in aggregate, by version
- [ ] Probes run: edit and command, denied edit, Subagent, failure, nested launch, resume
- [ ] All nineteen questions answered or listed as not verified
- [ ] Reference doc written with no personal or private data
- [ ] Independent review passed
- [ ] Seam map written with evidence
- [ ] Compatibility requirement written

**Fixtures**
- [ ] Scrubber with tests; deterministic output
- [ ] Fixtures for every generation and feature; one hand-written edge-case file
- [ ] README, guard test, un-ignore lines
- [ ] Surviving strings, keys and numbers read; joins verified
- [ ] Real Sessions in a gitignored folder
- [ ] Independent review passed on the committed state

**Build**
- [ ] etl: discovery, reader, mapping, unattended e2e, real-corpus e2e, Sessions over time
- [ ] search and reflect: tool classes, Outline, HTML, miner signals
- [ ] hooks: install, fire, edit paths, Session detection
- [ ] locks: enforcement and an honest `doctor`
- [ ] mail: Subagent handle
- [ ] watch: TaskDef type, stub binary, Run-to-Session link
- [ ] skills and agent files confirmed

**Keep it working**
- [ ] Upgrade routine run once against the latest version
