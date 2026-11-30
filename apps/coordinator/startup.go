//go:build unix

package coordinator

import (
	"context"
	"errors"
	"log"
	"os"
	"time"
)

// Bounds of the reconciliation a server runs when it starts.
const (
	// StartupLimit bounds the inputs one start reconciles; the rest stay
	// pending for `zdx-go coordinator reconcile`.
	StartupLimit = 64
	// StartupLeaseWait bounds the wait for a thread's run lease: a runner
	// of the stopped coordinator may still be stopping. A thread still
	// held after it keeps its inputs pending.
	StartupLeaseWait = 5 * time.Second
)

// leftBehind are the pending inputs that stopped coordinators left, by
// thread, oldest first, at most StartupLimit: those whose owner no longer
// runs. An input of a live coordinator (a `zdx-go coordinator turn`
// meanwhile, or this process) is still active and is not touched; nor is a
// record without an owner. A reused process id reads as alive, so such an
// input stays pending.
func leftBehind(home string, self int) (map[string][]Input, int) {
	all, err := Inputs(home)
	if err != nil {
		log.Printf("zdx-go coordinator: some kept inputs cannot be read; they are not reconciled: %v", err)
	}
	byThread := map[string][]Input{}
	n, skipped := 0, 0
	for _, in := range all {
		if in.State != StatePending || in.Owner == 0 || in.Owner == self || alive(in.Owner) {
			continue
		}
		if n == StartupLimit {
			skipped++
			continue
		}
		byThread[in.ThreadID] = append(byThread[in.ThreadID], in)
		n++
	}
	return byThread, skipped
}

// reconcileAtStart settles the inputs stopped coordinators left (Serve,
// before the first connection). Each thread is reconciled in its own
// goroutine under its run lease, as `reconcile` does: it never runs a
// turn, and an input it cannot settle stays as it was. Until its inputs
// are settled the thread is reconciling: submits wait in its queue, and a
// rerun is refused busy, so Try again sees the settled states.
func (s *Server) reconcileAtStart(ctx context.Context) {
	byThread, skipped := leftBehind(s.Home, os.Getpid())
	if skipped > 0 {
		log.Printf("zdx-go coordinator: %d more inputs of stopped coordinators stay pending (limit %d); reconcile them with zdx-go coordinator reconcile", skipped, StartupLimit)
	}
	for threadID, inputs := range byThread {
		th := &threadState{reconciling: true}
		s.mu.Lock()
		s.threads[threadID] = th
		s.mu.Unlock()
		s.startup.Add(1)
		go func() {
			defer s.startup.Done()
			s.reconcileThread(ctx, threadID, inputs)
			s.mu.Lock()
			th.reconciling = false
			start := len(th.queue) > 0 && th.running == nil && th.held == nil
			s.mu.Unlock()
			if start && ctx.Err() == nil {
				go s.drainThread(ctx, threadID)
			}
		}()
	}
}

// reconcileThread settles the inputs stopped coordinators left on one
// thread, under its run lease, taken once (waiting at most
// StartupLeaseWait). A thread another run still holds, and a server that
// stops meanwhile, leave its inputs pending.
func (s *Server) reconcileThread(ctx context.Context, threadID string, inputs []Input) {
	var lease *os.File
	for deadline := time.Now().Add(StartupLeaseWait); ; {
		var err error
		lease, err = lockLease(s.Home, threadID)
		if err == nil {
			break
		}
		if !errors.Is(err, errBusy) || time.Now().After(deadline) {
			log.Printf("zdx-go coordinator: %d inputs of thread %s, left by stopped coordinators, stay pending: %v", len(inputs), threadID, err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	defer releaseLease(lease)
	t := Turn{Home: s.Home, Runner: s.Runner, Env: s.Env}
	for _, in := range inputs {
		out, ok := settleLocked(ctx, t, in, lease)
		if ctx.Err() != nil {
			return
		}
		if ok {
			log.Printf("zdx-go coordinator: input %s of thread %s, left by stopped coordinator %d: %s: %s", in.ID, threadID, in.Owner, out.Result, out.Reason)
		}
	}
}
