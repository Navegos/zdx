//go:build unix

package coordinator

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/protocol"
)

// threadOpCase answers the runner's `engine thread-op` lines in a fake
// runner: each line is recorded in $DIR/ops.
const threadOpCase = `case " $* " in *" thread-op "*)
IFS= read -r line
printf '%s\n' "$line" >> "$DIR/ops"
case "$line" in
*coordinator_open_profile_thread*) echo '{"reply":"thread_opened","thread_id":"orc-1"}';;
*coordinator_thread_control*) echo '{"reply":"thread_control","output":{"ok":true,"data":{"ran":true}},"created":null}';;
*) echo '{"reply":"error","message":"unexpected"}';;
esac
exit 0;;
esac
`

// followProfile submits a followed profile turn on orc-1 and returns its
// events until turn_ended.
func followProfile(t *testing.T, home, root string, during func()) []map[string]any {
	t.Helper()
	conn, err := net.Dial("unix", protocol.SocketPath(home))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	line, _ := json.Marshal(map[string]any{"op": "submit", "thread_id": "orc-1", "root": root, "ordinary": false, "text": "go", "follow": "turn"})
	if _, err := conn.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	r := bufio.NewReader(conn)
	var events []map[string]any
	started := false
	for {
		raw, err := r.ReadBytes('\n')
		if err != nil {
			t.Fatalf("stream ended: %v %v", events, err)
		}
		var msg map[string]any
		_ = json.Unmarshal(raw, &msg)
		if msg["reply"] == "error" {
			t.Fatalf("submit: %v", msg)
		}
		ev, _ := msg["event"].(map[string]any)
		if ev == nil {
			continue
		}
		events = append(events, ev)
		if ev["type"] == "turn_started" && !started && during != nil {
			started = true
			go during()
		}
		if ev["type"] == "turn_ended" {
			return events
		}
	}
}

// A profile turn's thread-control call runs once, through the runner, as
// the turn's own thread (owner orc-1, with the coordinator's workers); a
// tool that is not a thread control is refused here and never reaches the
// runner. The model is offered the served thread controls.
func TestServerRunsAProfileTurnsServedThreadControlsOnly(t *testing.T) {
	f := newFixture(t)
	runner := f.runner(threadOpCase + helloAndGo + `cp "$(sed -n '/^--input$/{n;p;}' "$DIR/args")" "$DIR/input.json"
printf '%s\n' '{"tool_call":{"id":1,"tool":"Get_Thread_Status","input":{}}}'
IFS= read -r r1; printf '%s\n' "$r1" >> "$DIR/replies"
printf '%s\n' '{"tool_call":{"id":2,"tool":"Invoke_Subagent","input":{"prompt":"y"}}}'
IFS= read -r r2; printf '%s\n' "$r2" >> "$DIR/replies"
printf '%s\n' '` + finishedLine + `' '"persisted"'
`)
	served(t, f, runner, []string{"PATH=/usr/bin:/bin"})
	followProfile(t, f.home, f.root, nil)

	var input map[string]any
	if err := json.Unmarshal([]byte(f.read("input.json")), &input); err != nil || input["client"] != "service" {
		t.Fatalf("a profile turn is a service turn: %v %v", input, err)
	}
	if controls, _ := json.Marshal(input["thread_controls"]); string(controls) != `["Create_Thread","Send_Thread_Message","Get_Thread_Status","Update_Thread","Remove_Thread_Prompt","Cancel_Thread"]` {
		t.Fatalf("the served thread controls are offered: %s", controls)
	}
	if profile, ok := input["profile"].([]any); !ok || len(profile) != 0 {
		t.Fatalf("the turn carries its (no) workers: %v", input["profile"])
	}
	ops := strings.Split(strings.TrimSpace(f.read("ops")), "\n")
	if len(ops) != 2 || !strings.Contains(ops[0], "coordinator_open_profile_thread") {
		t.Fatalf("the thread is opened, then one call runs: %q", ops)
	}
	var call map[string]any
	_ = json.Unmarshal([]byte(ops[1]), &call)
	if call["op"] != "coordinator_thread_control" || call["owner_thread_id"] != "orc-1" || call["tool"] != "Get_Thread_Status" {
		t.Fatalf("the call acts for the turn's thread: %v", call)
	}
	replies := strings.Split(strings.TrimSpace(f.read("replies")), "\n")
	if len(replies) != 2 || !strings.Contains(replies[0], `"id":1`) || !strings.Contains(replies[0], `"ran":true`) ||
		!strings.Contains(replies[1], `"id":2`) || !strings.Contains(replies[1], "not_served") {
		t.Fatalf("one answer per call, the unserved one refused: %q", replies)
	}
}

// A thread-control call that arrives once the turn is cancelled is
// refused turn_ended and never runs.
func TestServerRefusesAThreadControlAfterCancel(t *testing.T) {
	f := newFixture(t)
	runner := f.runner(threadOpCase + helloAndGo + `trap 'printf "%s\n" "{\"tool_call\":{\"id\":7,\"tool\":\"Create_Thread\",\"input\":{\"prompt\":\"late\"}}}"; IFS= read -r r; printf "%s\n" "$r" >> "$DIR/replies"; printf "%s\n" "{\"event\":{\"type\":\"turn_finished\",\"status\":{\"status\":\"interrupted\"},\"final_text\":\"\",\"messages\":[],\"prior_message_count\":0}}" "\"persisted\""; exit 0' INT
touch "$DIR/running"
sleep 30 &
wait
`)
	served(t, f, runner, []string{"PATH=/usr/bin:/bin"})
	events := followProfile(t, f.home, f.root, func() {
		for i := 0; i < 100 && !f.exists("running"); i++ {
			time.Sleep(50 * time.Millisecond)
		}
		// Not raw: t.Fatal must not run off the test goroutine.
		if conn, err := net.Dial("unix", protocol.SocketPath(f.home)); err == nil {
			_, _ = conn.Write([]byte(`{"op":"cancel","thread_id":"orc-1"}` + "\n"))
			_, _ = bufio.NewReader(conn).ReadBytes('\n')
			conn.Close()
		}
	})
	if events[len(events)-1]["type"] != "turn_ended" {
		t.Fatalf("%v", events)
	}
	if reply := f.read("replies"); !strings.Contains(reply, `"id":7`) || !strings.Contains(reply, "turn_ended") {
		t.Fatalf("the late call is refused: %q", reply)
	}
	if strings.Contains(f.read("ops"), "coordinator_thread_control") {
		t.Fatalf("the late call ran: %q", f.read("ops"))
	}
}
