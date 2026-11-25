package acp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// JSON-RPC 2.0 error codes ACP uses.
const (
	codeParseError     = -32700
	codeInvalidRequest = -32600
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
	codeInternalError  = -32603
	// codeResourceNotFound is ACP's "Resource not found".
	codeResourceNotFound = -32002
)

// message is one JSON-RPC 2.0 line in either direction. A request has an
// id and a method, a notification only a method, a response an id and a
// result or an error.
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return e.Message }

// errorf is a JSON-RPC error a handler returns.
func errorf(code int, format string, args ...any) *rpcError {
	return &rpcError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// conn moves newline-delimited JSON-RPC messages over a reader and a
// writer (stdin and stdout). Writes are serialized, one message per line,
// so stdout carries only protocol messages.
type conn struct {
	in  *bufio.Reader
	mu  sync.Mutex
	out io.Writer
}

func newConn(in io.Reader, out io.Writer) *conn {
	return &conn{in: bufio.NewReader(in), out: out}
}

// errBadMessage is a line that is not a JSON-RPC message; the caller
// answers it with a parse error and goes on.
var errBadMessage = errors.New("bad message")

// read returns the next message, io.EOF at the end of the input, or
// errBadMessage for a line that does not parse. Blank lines are skipped.
func (c *conn) read() (*message, error) {
	for {
		line, err := c.in.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var m message
			if jerr := json.Unmarshal(line, &m); jerr != nil {
				return nil, fmt.Errorf("%w: %w", errBadMessage, jerr)
			}
			return &m, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func (c *conn) write(m message) error {
	m.JSONRPC = "2.0"
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.out.Write(buf.Bytes())
	return err
}

func (c *conn) notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.write(message{Method: method, Params: raw})
}

func (c *conn) reply(id json.RawMessage, result any) error {
	if result == nil {
		result = struct{}{}
	}
	return c.write(message{ID: id, Result: result})
}

func (c *conn) replyError(id json.RawMessage, e *rpcError) error {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return c.write(message{ID: id, Error: e})
}
