# apps/coordinator

Opt-in first slice of a Go engine coordinator (`zdx-go coordinator`): one ordinary turn through a pinned Rust runner (`zdx engine chat-turn`, child protocol 2, contract in `docs/SPEC.md` §18 "Chat turn runner" and "Go coordinator (pilot)"). Nothing in `zdx` execs it, and it changes no running service. Not in scope: persistent-profile turns and thread controls, steering, images, reruns, routes and delivery holds, queues.

## Files

- `turn.go`: `Run`/`Retry` (the turn: lease, turn files, runner, check, relay, outcome), the protocol 2 input file and stdout lines.
- `inputs.go`: the durable input store, `$ZDX_HOME/state/coordinator/inputs/<id>.json` (`0600`, it holds the user's text).
- `proc_unix.go` / `proc_other.go`: the run-lease `flock`, the runner's process group, signals.
- `cli/`: `zdx-go coordinator [--root ROOT] turn|inputs` (exit codes in the package doc).

## Rules

- The runner is the only writer of a thread file. Never write a thread event here: the coordinator has no fallback that runs or saves a turn, so a failure keeps the input instead (`not_started`: no runner got the go, retryable; `ambiguous`/`pending`: a runner may have started, never retried without `--accept-ambiguous`).
- The input is written before anything runs and removed only once the runner saved the turn (`turn_finished`, or `"persisted"`).
- The runner is an explicit absolute path (`--runner`, `$ZDX_COORDINATOR_RUNNER`), never PATH and never this binary. The check runs on the started process; protocol bumps follow the Rust side (`CHILD_PROTOCOL` in `crates/zdx-engine/src/orchestration/child_turn.rs`, pinned by its `protocol_wire_shape` test).
- The lease is Rust's (`zdx_engine::core::thread_lease`): an exclusive non-blocking `flock` on `$ZDX_HOME/run/thread-runs/<id>.lock`, passed as descriptor 3. Turn files go under `run/go-turns/`, never `run/chat-turns/` (the Rust service clears that one when it starts).

## Checks

- `cd apps && go test -race ./coordinator/...` (fake runners, portable `sh`).
- Real runners, opt-in (never built here): `ZDX_SHARED_TEST_RUNNER=<abs zdx, protocol 2> ZDX_SHARED_TEST_OLD_RUNNERS=<abs zdx>,… ZDX_SHARED_TEST_STRICT=1 go test -race -run TestReal ./coordinator/`.
