# apps/coordinator

Opt-in first slice of a Go engine coordinator (`zdx-go coordinator`): ordinary turns through a pinned Rust runner, one at a time or served on the engine socket (`serve`), (`zdx engine chat-turn`, child protocol 2, contract in `docs/SPEC.md` §18 "Chat turn runner" and "Go coordinator (pilot)"), including Telegram-routed text turns and their delivery holds for the bot. Nothing in `zdx` execs it, and it changes no running service. Orchestrator (persistent-profile) turns run with the six thread controls and real local workers. Not in scope: worker events and mirror topics, images, media operations.

## Files

- `turn.go`: `Run`/`Retry` (an attempt: lease, line count, turn files, runner, check, relay, outcome; a rerun of a recorded input), the protocol 2 input file and stdout lines.
- `server.go`: `Server` (`serve`): the engine socket for `apps/shared/chat` clients: `status`, `submit`, `subscribe`, `cancel`, and `catalog`/`update_thread`/the thread views relayed to the runner's `engine thread-op` (views root `Server.Root`); per-thread FIFO (bounded by `MaxQueued`), event fan-out, runners left draining background commands (`detach`), refusals.
- `holds.go`: delivery holds of routed turns (a port of the Rust service's `Hold`, `orphan_action`, `release`, `record_delivery` checks), the renderer subscription, `ReleaseTimeout`.
- `steers.go`: steers into a running turn (the steer file, `user_message_injected`, settling at the turn's end). `retry.go`: the target of a rerun submit (Try again): the thread's newest kept input, refused while any is `pending` or `ambiguous`.
- `workers.go`: orchestrator turns' thread controls (served set, `threadControl` through `thread-op coordinator_thread_control`, applying the changed workers and effects it answers), the workers (`zdx --thread ID exec` of the runner), and their `[worker update]` turns. `workerState.ctl` is held from describing the workers to applying the answer, and by a worker starting or ending a prompt: Rust decides on the workers exactly as they are. Steers into a running prompt go through its steer file and are settled from the exec's JSONL reports (`settleWorkerSteers`). Rust side: `crates/zdx-engine/src/orchestration/coordinator_ops.rs`.
- `reconcile.go`: `Reconcile` and the attempt's own recovery: `zdx engine reconcile-turn` under the held lease, and what each answer leaves the input as.
- `startup.go`: `serve`'s reconciliation at start of the `pending` inputs left by coordinators that no longer run (`owner`), per thread under its lease, bounded (`StartupLimit`, `StartupLeaseWait`).
- `inputs.go`: the durable input store, `$ZDX_HOME/state/coordinator/inputs/<id>.json` (`0600`, it holds the user's text).
- `proc_unix.go` / `proc_other.go`: the run-lease `flock`, the runner's process group, signals.
- `cli/`: `zdx-go coordinator [--root ROOT] turn|reconcile|inputs|discard|serve` (exit codes in the package doc).

## Rules

- Rust is the only writer of a thread file (the runner, and `reconcile-turn` for a stopped runner's failure). Never write a thread event here: a failure keeps the input instead (`not_started`, `recorded`, `ambiguous`; SPEC §18 "Go coordinator").
- Never run a turn whose message may already be saved, except as an explicit rerun (`--retry --rerun`, or a rerun submit on a `recorded` input) that `reconcile-turn` confirmed under the same lease. An answer the thread holds removes the input; anything the thread does not say stays `ambiguous`.
- `since_lines` is saved before the runner starts, so a `pending` input without it never started an attempt of its own. A `steered` one (saved before its steer line is written) may still be in the thread through another turn's runner: it is `ambiguous`, never `not_started`. Count lines as Rust's `line_count` does (`countLines`).
- The runner is an explicit absolute path (`--runner`, `$ZDX_COORDINATOR_RUNNER`), never PATH and never this binary. The check runs on the started process; protocol bumps follow the Rust side (`CHILD_PROTOCOL` in `crates/zdx-engine/src/orchestration/child_turn.rs`, pinned by its `protocol_wire_shape` test).
- Hold the runner's stdin open until the runner exits (`stdinHeldLine` follows the go): with no supervisor, the end of that pipe is how a runner that drains background commands learns the coordinator died (`TestRealServerDeathDuringABackgroundDrainMatchesRust`).
- A routed turn's lease is taken in `drainThread` and passed as `Turn.Lease`, so it outlives the attempt and covers the hold; release it only when the hold ends. A `record_delivery` write gets a duplicate of that lease (the write keeps it even when the hold ends meanwhile).
- A descriptor this process keeps for a while (a lease copy) is close-on-exec, set under `syscall.ForkLock`: a worker or runner started meanwhile would otherwise inherit the lease and hold the thread for its whole run (seen: a worker `zdx exec` held its orchestrator's lease, and the next update turn was refused as busy).
- `serve` must never share a home with an engine service: it refuses a live `run/engine.pid` or an answering socket, and holds `run/engine.pid` itself so `zdx engine serve` refuses. Report only capabilities it serves: clients gate every operation on them.
- The lease is Rust's (`zdx_engine::core::thread_lease`): an exclusive non-blocking `flock` on `$ZDX_HOME/run/thread-runs/<id>.lock`, passed as descriptor 3. Turn files go under `run/go-turns/`, never `run/chat-turns/` (the Rust service clears that one when it starts).

## Checks

- `cd apps && go test -race ./coordinator/...` (fake runners, portable `sh`).
- The bot against the coordinator, opt-in: from `apps/gateway`, `ZDX_GATEWAY_RUST_ZDX=<abs zdx> ZDX_GATEWAY_RUST_COORDINATOR=<abs zdx-go> ZDX_GATEWAY_RUST_STRICT=1 go test ./internal/bot -run 'TestRealRustOrdinaryTelegram|TestRealRustEngineCrash|TestRealRustRepeated|TestRealRustHolds|TestRealRustPlainTextSlice|TestRealRustCancel|TestRealRustSteer|TestRealRustRetry|TestRealRustOrchestrator'` (the gateway's real-Rust tests, with the socket served by `zdx-go coordinator serve`).
- Real runners, opt-in (never built here): `ZDX_SHARED_TEST_ZDX_GO=<abs zdx-go, for the unmodified ACP agent and chat TUI> ZDX_SHARED_TEST_TMUX=<abs tmux, the TUI's terminal> ZDX_SHARED_TEST_RUNNER=<abs zdx, protocol 2 with reconcile-turn and thread-op> ZDX_SHARED_TEST_NO_RECONCILE_RUNNER=<abs zdx, protocol 2 without it> ZDX_SHARED_TEST_OLD_RUNNERS=<abs zdx>,… ZDX_SHARED_TEST_STRICT=1 go test -race -run TestReal ./coordinator/`.
