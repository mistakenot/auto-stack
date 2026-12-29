# Image for the watch-flow scenario.
#
# The `builder` stage compiles the real `auto` binary once from monorepo source;
# the `host` target carries it into one container that stands in for one Host.
# A later service (for example a fake GitHub) adds its own target below and its
# own service in docker-compose.yaml; nothing here needs to change for it.
FROM golang:1.26-alpine AS builder
RUN apk add --no-cache git
WORKDIR /src
COPY . .
RUN cd auto-cli && go build -o /usr/local/bin/auto ./cmd/auto

# ── host: one Host id, one ~/.auto, real git and real tmux ───────────────────
FROM alpine:3.21 AS host
# bash is required, not a convenience: the launch script every Backend runs
# (backend.WriteLaunchScript) is `#!/usr/bin/env bash` and uses process
# substitution. Without it a Run is reported started and never executes.
RUN apk add --no-cache bash git tmux && \
    git config --global user.email "agent@harness.local" && \
    git config --global user.name "Agent Harness" && \
    git config --global init.defaultBranch main
COPY --from=builder /usr/local/bin/auto /usr/local/bin/auto
# The stub `claude` the Go e2e suite uses, copied as-is: no network, no model
# calls. It records every call (argv, cwd, prompt, mode) under
# /opt/stub-claude/stub-claude-calls and takes its mode from
# /opt/stub-claude/stub-claude-mode, the file beside the executable. That file
# is used rather than an environment variable because a tmux session takes its
# environment from the tmux server, not from the command that set the mode.
COPY auto-watch/internal/testutil/stubclaude/claude /opt/stub-claude/claude
COPY harness/scenarios/watch-flow/scripts/host-entrypoint.sh /host-entrypoint.sh
RUN chmod +x /opt/stub-claude/claude /host-entrypoint.sh
# First on PATH, so the daemon's tmux sessions resolve `claude` to the stub.
ENV PATH=/opt/stub-claude:$PATH
WORKDIR /workspace
ENTRYPOINT ["/host-entrypoint.sh"]
