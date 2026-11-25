// Package acp is `zdx-go acp`: an Agent Client Protocol (ACP v1) agent on
// stdin and stdout for editors such as Zed. It is a client of the engine
// service, like the chat TUI: each ACP session is one ZDX thread, each
// prompt one ordinary submit as the ACP client (the engine's ACP surface and
// instruction layer), and the thread's events become session updates.
// The engine runs the turn with its ordinary tools on the files on disk.
//
// Supported: initialize, session/new, session/load (a saved thread of the
// same project, its history replayed), session/prompt (text and
// resource_link blocks; resource text as context, advertised as
// embeddedContext), session/cancel, the
// model and thinking pickers as config options (session/set_config_option),
// the thread's title as session_info_update, and the context window as
// usage_update. Not supported, and not advertised: session/resume,
// session/list, and the other session methods, setting the title from the
// client, authentication, MCP servers from the client,
// permission requests, client file system and terminal calls, images, and
// modes.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tallesborges/zdx/apps/shared/chat"
	"github.com/tallesborges/zdx/apps/shared/protocol"
	"github.com/tallesborges/zdx/apps/shared/socket"
)

// required is what a session needs from the engine service.
var required = []string{
	protocol.CapOrdinarySubmit, protocol.CapAcpSubmit, protocol.CapSubscribeThread,
	protocol.CapCatalog, protocol.CapUpdateThread,
}

// requiredToLoad is what session/load needs besides required.
var requiredToLoad = []string{protocol.CapReopenThread, protocol.CapThreadViews}

// titleBudget bounds generating and storing a session's title.
const titleBudget = 3 * time.Minute

// maxTitleText is how much of the first prompt the title is made from.
const maxTitleText = 4000

// usageBudget bounds reading the thread's context usage.
const usageBudget = 10 * time.Second

// cancelBudget bounds one cancel request to the service.
const cancelBudget = 10 * time.Second

// Server is one ACP connection.
type Server struct {
	conn      *conn
	newClient func(root string) *chat.Client
	version   string
	log       *log.Logger

	mu       sync.Mutex
	sessions map[string]*session
	// requests are the request handlers that run off the read loop
	// (session/new, session/set_config_option, session/prompt).
	requests sync.WaitGroup

	// background is the work outside prompts (titles); stop cancels it.
	background sync.WaitGroup
	ctx        context.Context
	stop       context.CancelFunc
}

type session struct {
	id     string
	root   string
	client *chat.Client

	// mu guards the fields below and is never held across socket I/O, so
	// a cancel always gets it at once.
	mu sync.Mutex
	// active is the session's prompt from the moment it is read until its
	// reply, so a cancel finds it even while it waits for its turn.
	active *prompt
	// saved: the first prompt was submitted, so the thread exists. Before
	// that a model pick waits in pending and goes with the first prompt,
	// so opening a session writes no thread.
	saved   bool
	pending string
	// tail is closed when the last queued step is done. Picks and prompt
	// submits run one at a time in the order they were read (enqueue).
	tail chan struct{}
}

// enqueue takes the session's next place in line: wait is closed when the
// steps read before it are done, and done lets the next one run (more than
// once is fine). Called on the read loop, so the order is the read order.
func (sess *session) enqueue() (wait <-chan struct{}, done func()) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	prev, next := sess.tail, make(chan struct{})
	sess.tail = next
	var once sync.Once
	return prev, func() { once.Do(func() { close(next) }) }
}

func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// prompt is one session/prompt from the moment it is read until its reply.
//
// A cancel before its submit is claimed (it still waits for its place in
// line, or subscribes) means it is never sent: no turn, no title, the
// pending model pick kept. A cancel after the claim cannot take the submit
// back: it is sent for the input id the receipt names, and again when the
// turn starts (the input may have left the queue between). A submit whose
// receipt never comes names no input, so nothing is cancelled then.
type prompt struct {
	client   *chat.Client
	threadID string
	log      *log.Logger
	// stopped is closed by the first cancel.
	stopped chan struct{}

	mu        sync.Mutex
	inputID   uint64
	cancelled bool
}

// New returns a server that reads in and writes out. newClient opens the
// engine client of a session root; logs go to logOut (stderr).
func New(in io.Reader, out io.Writer, logOut io.Writer, version string, newClient func(root string) *chat.Client) *Server {
	ctx, stop := context.WithCancel(context.Background())
	return &Server{
		conn: newConn(in, out), newClient: newClient, version: version,
		log: log.New(logOut, "zdx-go acp: ", 0), sessions: map[string]*session{},
		ctx: ctx, stop: stop,
	}
}

// Run serves until the input ends, then cancels the turns of prompts still
// running and waits for them (up to wait).
func (s *Server) Run(wait time.Duration) error {
	for {
		m, err := s.conn.read()
		if errors.Is(err, errBadMessage) {
			s.log.Print(err)
			_ = s.conn.replyError(nil, errorf(codeParseError, "parse error"))
			continue
		}
		if err != nil {
			s.Close(wait)
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		s.dispatch(m)
	}
}

// Close cancels every running prompt and waits for their replies, and
// stops background work.
func (s *Server) Close(wait time.Duration) {
	s.stop()
	s.mu.Lock()
	for _, sess := range s.sessions {
		sess.mu.Lock()
		if sess.active != nil {
			sess.active.cancel()
		}
		sess.mu.Unlock()
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.requests.Wait(); s.background.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(wait):
		s.log.Print("prompts still running at exit")
	}
}

func (s *Server) dispatch(m *message) {
	if m.Method == "" {
		// A response: this agent sends no requests.
		return
	}
	if len(m.ID) == 0 {
		switch m.Method {
		case "session/cancel":
			var p cancelParams
			if json.Unmarshal(m.Params, &p) == nil {
				s.cancel(p.SessionID)
			}
		default:
			s.log.Printf("ignoring notification %s", m.Method)
		}
		return
	}
	// Handlers that talk to the engine run off the read loop, so a slow
	// engine never delays reading the next message (a cancel above all).
	// What must keep the read order is decided here, before they start.
	switch m.Method {
	case "initialize":
		result, err := s.initialize(m.Params)
		s.answer(m.ID, result, err)
	case "session/new":
		s.goAnswer(m.ID, func() (any, *rpcError) { return s.newSession(m.Params) })
	case "session/load":
		s.goAnswer(m.ID, func() (any, *rpcError) { return s.loadSession(m.Params) })
	case "session/set_config_option":
		run, err := s.setConfigOption(m.Params)
		if err != nil {
			s.answer(m.ID, nil, err)
			return
		}
		s.goAnswer(m.ID, run)
	case "session/prompt":
		run, err := s.prompt(m.Params)
		if err != nil {
			s.answer(m.ID, nil, err)
			return
		}
		s.goAnswer(m.ID, run)
	default:
		_ = s.conn.replyError(m.ID, errorf(codeMethodNotFound, "method not supported: %s", m.Method))
	}
}

// goAnswer runs a handler off the read loop and answers with its result.
func (s *Server) goAnswer(id json.RawMessage, run func() (any, *rpcError)) {
	s.requests.Add(1)
	go func() {
		defer s.requests.Done()
		result, err := run()
		s.answer(id, result, err)
	}()
}

func (s *Server) answer(id json.RawMessage, result any, err *rpcError) {
	if err != nil {
		_ = s.conn.replyError(id, err)
		return
	}
	if werr := s.conn.reply(id, result); werr != nil {
		s.log.Printf("write reply: %v", werr)
	}
}

func decode(raw json.RawMessage, v any) *rpcError {
	if len(raw) == 0 {
		return errorf(codeInvalidParams, "missing params")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return errorf(codeInvalidParams, "invalid params: %v", err)
	}
	return nil
}

func (s *Server) initialize(raw json.RawMessage) (any, *rpcError) {
	var p initializeParams
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	version := s.version
	if version == "" {
		version = "unknown"
	}
	return initializeResult{
		ProtocolVersion:   protocolVersion,
		AgentCapabilities: agentCapabilities{LoadSession: true, PromptCapabilities: promptCapabilities{EmbeddedContext: true}},
		AuthMethods:       []struct{}{},
		AgentInfo:         implementation{Name: "zdx", Title: "ZDX", Version: version},
	}, nil
}

func (s *Server) newSession(raw json.RawMessage) (any, *rpcError) {
	var p newSessionParams
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(p.CWD) {
		return nil, errorf(codeInvalidParams, "cwd must be an absolute path, got %q", p.CWD)
	}
	root := filepath.Clean(p.CWD)
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		return nil, errorf(codeInvalidParams, "cwd %s is not a directory", root)
	}
	if len(p.MCPServers) > 0 {
		s.log.Printf("ignoring %d MCP server(s) from the client: zdx acp does not support client MCP servers", len(p.MCPServers))
	}
	client := s.newClient(root)
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	if err := client.Require(ctx, required...); err != nil {
		return nil, errorf(codeInternalError, "%v", err)
	}
	sess := &session{id: chat.NewThreadID(), root: root, client: client, tail: closedChan()}
	result := newSessionResult{SessionID: sess.id}
	if pk, err := client.Picker(ctx, sess.id); err != nil {
		s.log.Printf("model picker: %v", err)
	} else if pk.ConfigError != nil {
		s.log.Printf("model picker: %s", *pk.ConfigError)
	} else {
		result.ConfigOptions = configOptions(pk, "")
	}
	s.mu.Lock()
	s.sessions[sess.id] = sess
	s.mu.Unlock()
	return result, nil
}

// loadSession reopens a saved thread as a session (session/load): the
// engine checks that a client in cwd may reopen it (catalog reopen), its
// stored history is replayed as session updates, and the session then
// continues the thread with its stored root, model, thinking level, and
// title. Nothing runs and nothing is written while it loads.
func (s *Server) loadSession(raw json.RawMessage) (any, *rpcError) {
	var p loadSessionParams
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, errorf(codeInvalidParams, "missing sessionId")
	}
	if !filepath.IsAbs(p.CWD) {
		return nil, errorf(codeInvalidParams, "cwd must be an absolute path, got %q", p.CWD)
	}
	cwd := filepath.Clean(p.CWD)
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return nil, errorf(codeInvalidParams, "cwd %s is not a directory", cwd)
	}
	if open := s.session(p.SessionID); open != nil {
		open.mu.Lock()
		busy := open.active != nil
		open.mu.Unlock()
		if busy {
			return nil, errorf(codeInvalidRequest, "a prompt is running in session %s", p.SessionID)
		}
	}
	if len(p.MCPServers) > 0 {
		s.log.Printf("ignoring %d MCP server(s) from the client: zdx acp does not support client MCP servers", len(p.MCPServers))
	}
	ctx, cancel := context.WithTimeout(s.ctx, 60*time.Second)
	defer cancel()
	probe := s.newClient(cwd)
	if err := probe.Require(ctx, append(append([]string(nil), required...), requiredToLoad...)...); err != nil {
		return nil, errorf(codeInternalError, "%v", err)
	}
	thread, err := probe.Reopen(ctx, p.SessionID)
	if err != nil {
		var se *protocol.ServiceError
		switch {
		case errors.As(err, &se) && se.Code == "not_found":
			return nil, errorf(codeResourceNotFound, "%s", se.Message)
		case errors.As(err, &se) && se.Code == "invalid":
			return nil, errorf(codeInvalidParams, "%s", se.Message)
		}
		return nil, errorf(codeInternalError, "%v", err)
	}
	client := s.newClient(thread.Root)
	if turn, err := client.RunningTurn(ctx, thread.ID); err != nil {
		return nil, errorf(codeInternalError, "%v", err)
	} else if turn != 0 {
		return nil, errorf(codeInvalidRequest, "a turn is running on thread %s in the engine; reopen it when it ends", thread.ID)
	}
	history, err := client.Thread(ctx, thread.ID, nil)
	if err != nil {
		return nil, errorf(codeInternalError, "%v", err)
	}
	if history.SourceID != "" && history.SourceID != thread.ID {
		return nil, errorf(codeInvalidParams, "thread %s points to another thread", thread.ID)
	}
	sess := &session{id: thread.ID, root: thread.Root, client: client, tail: closedChan(), saved: true}
	notify := func(update any) {
		if err := s.conn.notify("session/update", sessionNotification{SessionID: sess.id, Update: update}); err != nil {
			s.log.Printf("write update: %v", err)
		}
	}
	for _, update := range replayUpdates(sess.root, history.Activity) {
		notify(update)
	}
	if thread.Title != nil && *thread.Title != "" {
		notify(sessionInfoUpdate{SessionUpdate: "session_info_update", Title: *thread.Title})
	}
	result := loadSessionResult{}
	if pk, err := client.Picker(ctx, sess.id); err != nil {
		s.log.Printf("model picker: %v", err)
	} else if pk.ConfigError != nil {
		s.log.Printf("model picker: %s", *pk.ConfigError)
	} else {
		result.ConfigOptions = configOptions(pk, "")
	}
	s.sendUsage(sess)
	s.mu.Lock()
	s.sessions[sess.id] = sess
	s.mu.Unlock()
	return result, nil
}

// setConfigOption picks the session's model or thinking level. On a saved
// thread it is stored now (update_thread) and applies from the next turn;
// before the first prompt it waits and goes with it. It checks the request
// on the read loop and takes the session's place in line there; the
// returned step does the engine calls in that place.
func (s *Server) setConfigOption(raw json.RawMessage) (func() (any, *rpcError), *rpcError) {
	var p setConfigOptionParams
	if err := decode(raw, &p); err != nil {
		return nil, err
	}
	sess := s.session(p.SessionID)
	if sess == nil {
		return nil, errorf(codeInvalidParams, "unknown session %q", p.SessionID)
	}
	var value string
	if p.Type == "boolean" || json.Unmarshal(p.Value, &value) != nil {
		return nil, errorf(codeInvalidParams, "%s takes a value id", p.ConfigID)
	}
	wait, done := sess.enqueue()
	return func() (any, *rpcError) {
		defer done()
		<-wait
		return s.pick(sess, p.ConfigID, value)
	}, nil
}

// pick applies one pick in the session's place in line. The session lock
// is taken only to read and write its fields, never across a call.
func (s *Server) pick(sess *session, configID, value string) (any, *rpcError) {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	pk, err := sess.client.Picker(ctx, sess.id)
	if err != nil {
		return nil, errorf(codeInternalError, "%v", err)
	}
	if pk.ConfigError != nil {
		return nil, errorf(codeInternalError, "%s", *pk.ConfigError)
	}
	sess.mu.Lock()
	saved, pending := sess.saved, sess.pending
	sess.mu.Unlock()
	spec := pickSpec(pk, pending, configID, value)
	if spec == "" {
		return nil, errorf(codeInvalidParams, "%q is not a value of %q", value, configID)
	}
	if !saved {
		sess.mu.Lock()
		sess.pending = spec
		sess.mu.Unlock()
		return setConfigOptionResult{ConfigOptions: configOptions(pk, spec)}, nil
	}
	// The thread has its root already; a pick changes its model only.
	if _, err := sess.client.UpdateThread(ctx, chat.Update{ThreadID: sess.id, Model: ptr(spec)}); err != nil {
		return nil, errorf(codeInternalError, "%v", err)
	}
	if pk, err = sess.client.Picker(ctx, sess.id); err != nil {
		return nil, errorf(codeInternalError, "%v", err)
	}
	// Another model can have another window.
	s.sendUsage(sess)
	return setConfigOptionResult{ConfigOptions: configOptions(pk, "")}, nil
}

// sendUsage shows the thread's context window as the engine's status card
// reports it: the latest request's context against the current model's
// limit. Nothing is sent while the limit is unknown.
func (s *Server) sendUsage(sess *session) {
	ctx, cancel := context.WithTimeout(context.Background(), usageBudget)
	defer cancel()
	st, err := sess.client.Status(ctx, sess.id)
	if err != nil {
		s.log.Printf("context usage: %v", err)
		return
	}
	if st.ConfigError != nil || st.ContextLimit == 0 {
		return
	}
	if err := s.conn.notify("session/update", sessionNotification{SessionID: sess.id, Update: usageUpdate{SessionUpdate: "usage_update", Used: st.ContextTokens, Size: st.ContextLimit}}); err != nil {
		s.log.Printf("write update: %v", err)
	}
}

func ptr(s string) **string { p := &s; return &p }

// startThread claims the session's first prompt: it returns whether this
// prompt creates the thread, and the model pick waiting for it.
func (sess *session) startThread() (bool, string) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.saved {
		return false, ""
	}
	pending := sess.pending
	sess.saved, sess.pending = true, ""
	return true, pending
}

// unstart gives the claim back when the first prompt did not reach the
// service.
func (sess *session) unstart(pending string) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.saved, sess.pending = false, pending
}

// title names the thread from its first prompt with the engine's title
// generation, stores it, and shows it in the client.
func (s *Server) title(sess *session, text string) {
	defer s.background.Done()
	ctx, cancel := context.WithTimeout(s.ctx, titleBudget)
	defer cancel()
	t, err := sess.client.AutoTitle(ctx, sess.id, head(text, maxTitleText))
	if err != nil {
		if s.ctx.Err() == nil {
			s.log.Printf("title: %v", err)
		}
		return
	}
	if t == "" {
		return
	}
	if err := s.conn.notify("session/update", sessionNotification{SessionID: sess.id, Update: sessionInfoUpdate{SessionUpdate: "session_info_update", Title: t}}); err != nil {
		s.log.Printf("write update: %v", err)
	}
}

func (s *Server) session(id string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

func (s *Server) cancel(sessionID string) {
	sess := s.session(sessionID)
	if sess == nil {
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.active != nil {
		sess.active.cancel()
	}
}

func (p *prompt) cancel() {
	p.mu.Lock()
	if !p.cancelled {
		close(p.stopped)
	}
	p.cancelled = true
	id := p.inputID
	p.mu.Unlock()
	if id != 0 {
		go p.send(id)
	}
}

// claim is the last moment a cancel keeps the prompt from being sent: it
// returns false when one came first. A cancel after it waits for the
// receipt's input id (submitted).
func (p *prompt) claim() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.cancelled
}

func (p *prompt) isCancelled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cancelled
}

// submitted records the input id and sends a cancel that arrived first.
func (p *prompt) submitted(id uint64) {
	p.mu.Lock()
	p.inputID = id
	cancelled := p.cancelled
	p.mu.Unlock()
	if cancelled {
		go p.send(id)
	}
}

// started sends a requested cancel again once the turn runs.
func (p *prompt) started() {
	p.mu.Lock()
	id, cancelled := p.inputID, p.cancelled
	p.mu.Unlock()
	if cancelled {
		go p.send(id)
	}
}

func (p *prompt) send(inputID uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), cancelBudget)
	defer cancel()
	if err := p.client.CancelInput(ctx, p.threadID, inputID); err != nil {
		p.log.Printf("cancel: %v", err)
	}
}

// prompt checks a session/prompt on the read loop, makes it the session's
// active prompt (so a cancel read after it finds it), and takes the
// session's place in line; the returned step runs the turn.
func (s *Server) prompt(raw json.RawMessage) (func() (any, *rpcError), *rpcError) {
	var params promptParams
	if err := decode(raw, &params); err != nil {
		return nil, err
	}
	sess := s.session(params.SessionID)
	if sess == nil {
		return nil, errorf(codeInvalidParams, "unknown session %q", params.SessionID)
	}
	text, rerr := promptText(params.Prompt, s.log)
	if rerr != nil {
		return nil, rerr
	}
	if strings.TrimSpace(text) == "" {
		return nil, errorf(codeInvalidParams, "the prompt has no text")
	}
	p := &prompt{client: sess.client, threadID: sess.id, log: s.log, stopped: make(chan struct{})}
	sess.mu.Lock()
	if sess.active != nil {
		sess.mu.Unlock()
		return nil, errorf(codeInvalidRequest, "a prompt is already running in this session")
	}
	sess.active = p
	sess.mu.Unlock()
	wait, done := sess.enqueue()
	return func() (any, *rpcError) {
		defer func() {
			sess.mu.Lock()
			sess.active = nil
			sess.mu.Unlock()
		}()
		// The place in line is held until the submit: picks read after the
		// prompt apply from the next turn, picks read before it already to
		// this one.
		select {
		case <-wait:
		case <-p.stopped:
			// Cancelled while it waits: answer now, and give the place in
			// line up only once the steps before it are done, so what
			// was read after it still runs in order.
			go func() { <-wait; done() }()
			return promptResult{StopReason: stopCancelled}, nil
		}
		defer done()
		return s.runPrompt(sess, p, text, done)
	}, nil
}

// runPrompt submits a prompt and follows its turn to the reply; submitted
// is called once the submit is done.
func (s *Server) runPrompt(sess *session, p *prompt, text string, submitted func()) (any, *rpcError) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	// Subscribe first: the turn's events go only to subscribers connected
	// when they are emitted.
	sub, err := sess.client.Subscribe(ctx, sess.id)
	if err != nil {
		if p.isCancelled() {
			return promptResult{StopReason: stopCancelled}, nil
		}
		return nil, errorf(codeInternalError, "%v", err)
	}
	// Nothing was sent for this prompt yet: a cancel so far ends it here.
	if !p.claim() {
		return promptResult{StopReason: stopCancelled}, nil
	}
	first, pending := sess.startThread()
	if first && pending != "" {
		// Stored with the thread's root, so the first turn already runs it.
		if _, err := sess.client.UpdateThread(ctx, chat.Update{ThreadID: sess.id, Root: sess.root, Model: ptr(pending)}); err != nil {
			sess.unstart(pending)
			return nil, errorf(codeInternalError, "model: %v", err)
		}
	}
	receipt, err := sess.client.Submit(ctx, chat.SubmitRequest{ThreadID: sess.id, Text: text, ACP: true})
	if err != nil {
		if first {
			sess.unstart(pending)
		}
		if p.isCancelled() {
			if !errors.Is(err, socket.ErrRequestNotSent) {
				// It may have been queued, but without a receipt no input
				// can be named, and cancelling another would be wrong.
				s.log.Printf("cancelled prompt: the submit's outcome is unknown, so no input was cancelled: %v", err)
			}
			return promptResult{StopReason: stopCancelled}, nil
		}
		return nil, errorf(codeInternalError, "%v", err)
	}
	p.submitted(receipt.InputID)
	submitted()
	if first {
		s.background.Add(1)
		go s.title(sess, text)
	}

	view := newTurnView(sess.root, func(update any) {
		if err := s.conn.notify("session/update", sessionNotification{SessionID: sess.id, Update: update}); err != nil {
			s.log.Printf("write update: %v", err)
		}
	})
	var turn uint64
	for ev := range sub.Events {
		switch ev.Type {
		case chat.EventTurnStarted:
			for _, in := range ev.Inputs {
				if in.InputID == receipt.InputID {
					turn = ev.TurnID
					p.started()
				}
			}
		case chat.EventAgent:
			if turn == 0 || ev.TurnID != turn {
				continue
			}
			a, err := ev.Agent()
			if err != nil {
				s.log.Printf("decode agent event: %v", err)
				continue
			}
			view.handle(a)
		case chat.EventTurnEnded:
			if turn != 0 && ev.TurnID == turn {
				s.sendUsage(sess)
				reason, failure := view.stopReason(p.isCancelled())
				if failure != "" {
					return nil, errorf(codeInternalError, "%s", failure)
				}
				return promptResult{StopReason: reason}, nil
			}
		case chat.EventInputsDropped:
			if turn == 0 && containsID(ev.InputIDs, receipt.InputID) {
				if p.isCancelled() {
					return promptResult{StopReason: stopCancelled}, nil
				}
				return nil, errorf(codeInternalError, "the engine service dropped the message without running it")
			}
		}
	}
	if p.isCancelled() {
		return promptResult{StopReason: stopCancelled}, nil
	}
	reason := "the engine service closed the connection before the turn ended"
	if err := sub.Err(); err != nil {
		reason = fmt.Sprintf("%s: %v", reason, err)
	}
	return nil, errorf(codeInternalError, "%s", reason)
}

func containsID(ids []uint64, id uint64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// promptText is the user message of a prompt: text blocks as they are,
// links as their file path, and embedded resource text as context. The
// text of a resource is the editor's own (a selection with unsaved lines,
// terminal output, a branch diff): it is passed on as sent, never read
// again from disk or Git. A whole local file (a file URI without a line
// range, Zed's @-file mention) is sent as its path instead, like a
// resource_link: its tools read the saved file, so the editor's copy (its
// buffer, or an outline of a large file) is left out.
//
// The attached text of one prompt is at most maxContextBytes; a larger
// prompt is refused here, before anything is sent, so the session stays as
// it was.
func promptText(blocks []contentBlock, logger *log.Logger) (string, *rpcError) {
	var b strings.Builder
	total, largest, largestRef := 0, 0, ""
	for _, block := range blocks {
		switch block.Type {
		case "text":
			b.WriteString(block.Text)
		case "resource_link":
			b.WriteString(mention(block.URI, block.Name))
		case "resource":
			if block.Resource == nil {
				continue
			}
			if block.Resource.Text == nil || isWholeFile(block.Resource.URI) {
				b.WriteString(mention(block.Resource.URI, ""))
				continue
			}
			ref, text := mentionTarget(block.Resource.URI), *block.Resource.Text
			total += len(text)
			if len(text) > largest {
				largest, largestRef = len(text), ref
			}
			b.WriteString(contextBlock(ref, text))
		default:
			logger.Printf("ignoring a %s prompt block: not supported", block.Type)
		}
	}
	if total > maxContextBytes {
		return "", errorf(codeInvalidParams,
			"the attached editor context is %s, more than the %s a prompt may attach (the largest part, %s, is %s); nothing was sent. Attach a smaller selection or diff, or mention whole files, which ZDX reads from disk with its tools",
			byteSize(total), byteSize(maxContextBytes), largestRef, byteSize(largest))
	}
	return b.String(), nil
}

// maxContextBytes bounds the editor text one prompt attaches (selections,
// terminal output, branch diffs, and the other embedded resources), in
// bytes. 128 KiB is about 32 to 45 thousand tokens: room for a real
// selection or feature-branch diff in a 128k-token window. The thread
// keeps the text, so every later request of the session sends it again.
const maxContextBytes = 128 << 10

func byteSize(n int) string {
	if n < 1<<10 {
		return fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("%.1f KiB (%d bytes)", float64(n)/(1<<10), n)
}

// contextBlock frames one attachment. Its tag is `context`, or
// `context-1`, `context-2`, … when the text holds the tag already, so the
// text can never close or open its own block; the ref is escaped, so it
// cannot end the opening tag. The text itself stays byte for byte. This
// framing only keeps the block's bounds clear: it does not make the text
// any less able to carry instructions.
func contextBlock(ref, text string) string {
	tag := "context"
	for n := 1; strings.Contains(text, "<"+tag) || strings.Contains(text, "</"+tag); n++ {
		tag = fmt.Sprintf("context-%d", n)
	}
	return "\n<" + tag + " ref=\"" + attrValue(ref) + "\">\n" + text + "\n</" + tag + ">\n"
}

// attrValue escapes a ref for a double-quoted attribute: `&`, `<`, `>`,
// `"`, and control characters become character references.
func attrValue(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '&':
			b.WriteString("&amp;")
		case r == '<':
			b.WriteString("&lt;")
		case r == '>':
			b.WriteString("&gt;")
		case r == '"':
			b.WriteString("&quot;")
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "&#x%X;", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// localFile parses a file URI on this machine (no host, or localhost); its
// Path is decoded, so `%20` or `%23` in a name is a space or `#`.
func localFile(uri string) (*url.URL, bool) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || u.Path == "" || u.Host != "" && u.Host != "localhost" {
		return nil, false
	}
	return u, true
}

// isWholeFile reports a local file URI with no fragment. Zed 1.29.3 writes
// a file (or directory) mention as `file:///path`, and a selection or a
// symbol with its lines as `#L5:15`.
func isWholeFile(uri string) bool {
	u, ok := localFile(uri)
	return ok && u.Fragment == ""
}

// mentionTarget is a local file URI's decoded path (with its line range as
// `:5-15`, or another fragment as `#…`), or the URI itself.
func mentionTarget(uri string) string {
	u, ok := localFile(uri)
	if !ok {
		return uri
	}
	if u.Fragment != "" {
		return u.Path + lineRange(u.Fragment)
	}
	return u.Path
}

// lineRange writes a line fragment (`L5:15`, Zed's form, or `L5-15`,
// `L5-L15`, `L5`; 1-based and inclusive) as `:5-15` or `:5`, so it does not
// read as a line and a column. Any other fragment stays `#…`.
func lineRange(fragment string) string {
	rest, ok := strings.CutPrefix(fragment, "L")
	if !ok {
		return "#" + fragment
	}
	start, end, hasEnd := strings.Cut(rest, ":")
	if !hasEnd {
		start, end, hasEnd = strings.Cut(rest, "-")
		end = strings.TrimPrefix(end, "L")
	}
	if !isLine(start) || hasEnd && !isLine(end) {
		return "#" + fragment
	}
	if !hasEnd || start == end {
		return ":" + start
	}
	return ":" + start + "-" + end
}

func isLine(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func mention(uri, name string) string {
	target := mentionTarget(uri)
	if target != uri || name == "" {
		return "`" + target + "`"
	}
	return "[" + name + "](" + uri + ")"
}
