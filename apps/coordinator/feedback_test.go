//go:build unix

package coordinator

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// prepareCase answers a fake runner's coordinator_feedback_prepare: it logs
// the line to $DIR/prepares, waits for $DIR/release, and answers a
// duplicate receipt.
const prepareCase = `case " $* " in *" thread-op "*)
IFS= read -r line
case "$line" in *coordinator_feedback_prepare*)
printf '%s\n' "$line" >> "$DIR/prepares"
while [ ! -e "$DIR/release" ]; do sleep 0.05; done
echo '{"reply":"feedback_prepared","status":"duplicate","receipt":{"status":"duplicate","thread_id":"telegram-7","annotations":0,"stale":false}}'
exit 0;; esac;; esac
`

func feedbackLine(id string) string {
	return `{"op":"feedback_submit","thread_id":"telegram-7","user_id":7,"root":"/r","submission":"{\"submission_id\":\"` + id + `\"}"}`
}

// The gate: FeedbackConcurrency submissions are prepared at once, the next
// is busy, and an id being sent is in_flight; once they end, the same id
// is sent again. A duplicate's receipt is the runner's, as a feedback
// reply.
func TestServerGatesFeedback(t *testing.T) {
	f := newFixture(t)
	served(t, f, f.runner(prepareCase+echoRunner), []string{"PATH=/usr/bin:/bin"})
	var wg sync.WaitGroup
	replies := make(chan map[string]any, FeedbackConcurrency)
	for i := range FeedbackConcurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replies <- raw(t, f.home, feedbackLine("sub-"+itoa(i)))
		}()
	}
	for deadline := time.Now().Add(10 * time.Second); strings.Count(f.read("prepares"), "\n") < FeedbackConcurrency; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("prepares %q", f.read("prepares"))
		}
	}
	if reply := raw(t, f.home, feedbackLine("sub-0")); reply["code"] != "in_flight" {
		t.Fatalf("the same id: %v", reply)
	}
	if reply := raw(t, f.home, feedbackLine("sub-other")); reply["code"] != "busy" || reply["message"] != "Another feedback upload is in progress. Try again in a moment." {
		t.Fatalf("a third: %v", reply)
	}
	f.touch("release")
	wg.Wait()
	close(replies)
	for reply := range replies {
		if reply["reply"] != "feedback" || reply["status"] != "duplicate" || reply["thread_id"] != "telegram-7" {
			t.Fatalf("%v", reply)
		}
	}
	if reply := raw(t, f.home, feedbackLine("sub-0")); reply["reply"] != "feedback" {
		t.Fatalf("the same id after: %v", reply)
	}
}
