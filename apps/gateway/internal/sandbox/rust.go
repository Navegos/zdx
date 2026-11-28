package sandbox

import (
	"os"
	"strings"
	"testing"
)

// Real-Rust tests run against a prebuilt zdx named by RustBinaryEnv. By
// default they skip without one, or on a binary that lacks a feature they
// check. With RustStrictEnv=1 every such skip fails instead: a gate run
// against the binary that should have everything cannot pass by skipping.
const (
	RustBinaryEnv = "ZDX_GATEWAY_RUST_ZDX"
	RustStrictEnv = "ZDX_GATEWAY_RUST_STRICT"
	// RustChatTurnsEnv selects where the engine runs chat turns
	// (`[engine] chat_turns`): unset keeps the binary's default, else
	// "in_process" or "child".
	RustChatTurnsEnv = "ZDX_GATEWAY_RUST_CHAT_TURNS"
	// CoordinatorEnv names an absolute zdx-go: the engine socket is then
	// served by its Go coordinator (`zdx-go coordinator serve`), which runs
	// every turn through the zdx of RustBinaryEnv as its pinned runner.
	CoordinatorEnv = "ZDX_GATEWAY_RUST_COORDINATOR"
	// OldRunnersEnv is a comma-separated list of absolute real zdx builds
	// that cannot run the Go coordinator's workers (from before the worker
	// exec contract), for the coordinator's runner pairing checks.
	OldRunnersEnv = "ZDX_GATEWAY_RUST_OLD_RUNNERS"
	// ZdxGoEnv names the absolute zdx-go built with the zdx of
	// RustBinaryEnv, for tests whose zdx execs zdx-go (`zdx service`).
	// Unset, CoordinatorEnv is used.
	ZdxGoEnv = "ZDX_GATEWAY_RUST_ZDX_GO"
)

// ZdxGo is the zdx-go paired with RustBinary (ZdxGoEnv, else
// CoordinatorEnv); it skips (strict: fails) when neither is set.
func ZdxGo(t testing.TB) string {
	t.Helper()
	bin := os.Getenv(ZdxGoEnv)
	if bin == "" {
		bin = os.Getenv(CoordinatorEnv)
	}
	if bin == "" {
		RustFeatureMissing(t, ZdxGoEnv+" (or "+CoordinatorEnv+") not set")
	}
	if bin[0] != '/' {
		t.Fatalf("%s=%q: want an absolute path", ZdxGoEnv, bin)
	}
	return bin
}

// OldRunners are the builds of OldRunnersEnv; it skips (strict: fails)
// when none is set.
func OldRunners(t testing.TB) []string {
	t.Helper()
	list := os.Getenv(OldRunnersEnv)
	if list == "" {
		RustFeatureMissing(t, OldRunnersEnv+" not set")
	}
	var out []string
	for _, bin := range strings.Split(list, ",") {
		if bin == "" || bin[0] != '/' {
			t.Fatalf("%s=%q: want absolute paths", OldRunnersEnv, list)
		}
		out = append(out, bin)
	}
	return out
}

// Coordinator is the zdx-go whose coordinator serves the engine socket, or
// "" for a Rust engine service.
func Coordinator(t testing.TB) string {
	t.Helper()
	bin := os.Getenv(CoordinatorEnv)
	if bin != "" && (bin[0] != '/' || os.Getenv(RustChatTurnsEnv) != "") {
		t.Fatalf("%s=%q: want an absolute path, without %s", CoordinatorEnv, bin, RustChatTurnsEnv)
	}
	return bin
}

// RustChatTurns is the chat turn runner the run asks for: "" (unset),
// "in_process", or "child". Any other value fails the test.
func RustChatTurns(t testing.TB) string {
	t.Helper()
	switch v := os.Getenv(RustChatTurnsEnv); v {
	case "", "in_process", "child":
		return v
	default:
		t.Fatalf("%s=%q: want in_process or child", RustChatTurnsEnv, v)
		return ""
	}
}

// RustBinary is the zdx binary of real-Rust tests; it skips (strict: fails)
// when none is set.
func RustBinary(t testing.TB) string {
	t.Helper()
	bin := os.Getenv(RustBinaryEnv)
	if bin == "" {
		RustFeatureMissing(t, RustBinaryEnv+" not set")
	}
	return bin
}

// RustFeatureMissing skips the test (strict: fails it) because the binary
// lacks what it checks.
func RustFeatureMissing(t testing.TB, why string) {
	t.Helper()
	if os.Getenv(RustStrictEnv) != "" {
		t.Fatalf("%s=%s: %s", RustStrictEnv, os.Getenv(RustStrictEnv), why)
	}
	t.Skip(why)
}
