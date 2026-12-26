package clitransport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const rpcInitialScannerBufBytes = 64 * 1024

var (
	errRPCClosed = errors.New("CLI RPC client closed")
	errRPCPanic  = errors.New("CLI RPC handler panic")
)

// RPCEnvelope keeps the method-specific payload opaque to the stdio transport.
// JSON-RPC IDs may be numbers or strings. Replies preserve the original ID.
type RPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError reports a remote error for a single request.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Error includes the code and message from the remote server.
//
// A server that rejects a request can report an invalid argument.
//
//	CLI RPC error (-32602): invalid argument
func (e *RPCError) Error() string {
	return fmt.Sprintf("CLI RPC error (%d): %s", e.Code, e.Message)
}

type rpcPending struct {
	reply   chan rpcReply
	updates *Subscription
}

type rpcReply struct {
	result json.RawMessage
	err    error
}

// RPCClient correlates concurrent requests over newline-delimited JSON.
type RPCClient struct {
	stdin         io.WriteCloser
	stdout        io.ReadCloser
	version       string
	writing       chan struct{}
	nextID        atomic.Int64
	mu            sync.Mutex
	closed        bool
	pending       map[string]rpcPending
	subscriptions map[string]*Subscription
	controls      chan RPCEnvelope
	done          chan struct{}
	closeOnce     sync.Once
}

// NewRPCClient starts a reader on the supervised worker's pipes.
//
// The reader uses route to identify each request's events. A separate
// worker invokes handle for messages without a subscription.
//
//   - A notification invokes handle without a request ID.
//   - A server request invokes handle with its original ID.
func NewRPCClient(
	stdin io.WriteCloser,
	stdout io.ReadCloser,
	version string,
	maxLineBytes int,
	handle func(client *RPCClient, message RPCEnvelope),
	route func(message RPCEnvelope) string,
) *RPCClient {
	client := &RPCClient{
		stdin:         stdin,
		stdout:        stdout,
		version:       version,
		writing:       make(chan struct{}, 1),
		nextID:        atomic.Int64{},
		mu:            sync.Mutex{},
		closed:        false,
		pending:       make(map[string]rpcPending),
		subscriptions: make(map[string]*Subscription),
		controls:      make(chan RPCEnvelope, rpcEventLimit),
		done:          make(chan struct{}),
		closeOnce:     sync.Once{},
	}

	client.startControls(handle)

	failure := errRPCClosed
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				failure = errRPCPanic
				slog.Error("clitransport.rpc.handler_panic", "err", failure)
			}

			client.shutdown(failure)
		}()

		if err := client.readLoop(maxLineBytes, route); err != nil {
			failure = err
		}
	}()

	return client
}

// Done closes when the client stops accepting calls.
//
// Drivers check this channel before reusing a worker.
//
//   - When the worker exits, the driver can discard its sessions.
func (c *RPCClient) Done() <-chan struct{} { return c.done }

// Close fails outstanding calls and closes the worker pipes.
//
// Only the first close interrupts the reader.
//
//   - A caller waiting for a reply receives "CLI RPC client closed".
func (c *RPCClient) Close() error {
	c.shutdown(errRPCClosed)

	return nil
}

// Call waits for a matching reply, worker exit or cancellation.
//
// The caller receives the result from the response with the matching ID.
//
//	{"id":1,"result":{"status":"ready"}}
//	Output: {"status":"ready"}
func (c *RPCClient) Call(
	ctx context.Context,
	method string,
	params json.RawMessage,
) (json.RawMessage, error) {
	return c.call(ctx, method, params, nil, nil)
}

// RPCParams restricts request encoding to protocol payloads.
type RPCParams interface{ RPCParams() }

// RPCResult restricts result decoding to protocol response pointers.
type RPCResult interface{ RPCResult() }

// EncodeParams encodes the parameters of one RPC method.
//
// The caller supplies the method name for diagnostics.
//
//	{"sessionId":"session-1"}
func EncodeParams(method string, params RPCParams) (json.RawMessage, error) {
	body, err := json.Marshal(params)
	if err != nil {
		slog.Warn("clitransport.rpc.encode_params_failed", "method", method, "err", err)

		return nil, fmt.Errorf("encode CLI %s parameters: %w", method, err)
	}

	return body, nil
}

// DecodeResult decodes the remote response into a typed destination.
//
// Methods without a return value can supply nil.
//
//   - Malformed JSON produces a decoding error with the method name.
func DecodeResult(method string, raw json.RawMessage, result RPCResult) error {
	if result == nil {
		return nil
	}

	if err := json.Unmarshal(raw, result); err != nil {
		slog.Warn("clitransport.rpc.decode_result_failed", "method", method, "err", err)

		return fmt.Errorf("decode CLI %s result: %w", method, err)
	}

	return nil
}

// CallTyped sends a typed request and decodes the matching result.
//
// Pass nil for the result when a method only acknowledges a request.
//
//   - Remote errors preserve the server's code and message.
func (c *RPCClient) CallTyped(
	ctx context.Context,
	method string,
	params RPCParams,
	result RPCResult,
) error {
	return c.callTyped(ctx, method, params, result, nil, nil)
}

// CallWithUpdates processes events before decoding the method's reply.
//
// The reader closes the subscription at the exact response boundary.
// The calling goroutine processes the queued events in order.
//
//   - The final update completes before the caller receives its result.
func (c *RPCClient) CallWithUpdates(
	ctx context.Context,
	method string,
	params RPCParams,
	result RPCResult,
	key string,
	consume func(message RPCEnvelope) error,
) error {
	updates, err := c.Subscribe(key)
	if err != nil {
		return err
	}
	defer updates.Close()

	return c.callTyped(ctx, method, params, result, updates, consume)
}

// WriteEnvelope sends one request, reply or notification without waiting.
//
// The client writes a single line with the configured protocol version.
//
//	{"jsonrpc":"2.0","method":"initialized"}
func (c *RPCClient) WriteEnvelope(ctx context.Context, envelope RPCEnvelope) error {
	envelope.JSONRPC = c.version
	raw, err := json.Marshal(envelope)
	if err != nil {
		slog.Warn("clitransport.rpc.encode_failed", "err", err)

		return fmt.Errorf("encode CLI RPC message: %w", err)
	}

	raw = append(raw, '\n')
	select {
	case c.writing <- struct{}{}:
		defer func() { <-c.writing }()
	case <-ctx.Done():
		return rpcCancellation(ctx, envelope.Method)
	case <-c.done:
		return errRPCClosed
	}

	if ctx.Err() != nil {
		return rpcCancellation(ctx, envelope.Method)
	}

	// A canceled write may have left a partial line in the worker's input.
	// Closing the pipes interrupts the write and prevents reuse of that worker.
	stop := context.AfterFunc(ctx, func() { c.shutdown(errRPCClosed) })
	written, err := c.stdin.Write(raw)
	stop()
	if err == nil && written == len(raw) {
		return nil
	}

	c.shutdown(errRPCClosed)
	if ctx.Err() != nil {
		return rpcCancellation(ctx, envelope.Method)
	}

	if err == nil {
		err = io.ErrShortWrite
	}

	slog.WarnContext(ctx, "clitransport.rpc.write_failed", "err", err)

	return fmt.Errorf("write CLI RPC message: %w", err)
}

func (c *RPCClient) shutdown(failure error) {
	c.closeOnce.Do(func() {
		c.failPending(failure)
		close(c.done)
		_ = c.stdin.Close()
		_ = c.stdout.Close()
	})
}

func (c *RPCClient) call(
	ctx context.Context,
	method string,
	params json.RawMessage,
	updates *Subscription,
	consume func(message RPCEnvelope) error,
) (json.RawMessage, error) {
	if ctx.Err() != nil {
		return nil, rpcCancellation(ctx, method)
	}

	key := strconv.FormatInt(c.nextID.Add(1), 10)
	replyCh := make(chan rpcReply, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()

		return nil, errRPCClosed
	}

	c.pending[key] = rpcPending{reply: replyCh, updates: updates}
	c.mu.Unlock()
	defer c.removePending(key)
	var request RPCEnvelope
	request.Method = method
	request.ID = json.RawMessage(key)
	request.Params = params
	if err := c.WriteEnvelope(ctx, request); err != nil {
		return nil, err
	}

	if updates != nil {
		if err := updates.drain(ctx, consume); err != nil {
			return nil, err
		}
	}

	select {
	case reply := <-replyCh:
		return reply.result, reply.err
	case <-ctx.Done():
		return nil, rpcCancellation(ctx, method)
	}
}

func rpcCancellation(ctx context.Context, method string) error {
	slog.WarnContext(ctx, "clitransport.rpc.cancelled", "method", method, "err", ctx.Err())

	return fmt.Errorf("cancel CLI %s: %w", method, ctx.Err())
}

func (c *RPCClient) readLoop(
	maxLineBytes int,
	route func(message RPCEnvelope) string,
) error {
	scanner := bufio.NewScanner(c.stdout)
	scanner.Buffer(make([]byte, 0, min(rpcInitialScannerBufBytes, maxLineBytes)), maxLineBytes)

	for scanner.Scan() {
		var msg RPCEnvelope
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			slog.Warn("clitransport.rpc.invalid_message", "err", err)

			continue
		}

		switch {
		case msg.Method != "":
			if err := c.dispatch(msg, route); err != nil {
				return err
			}
		case len(msg.ID) > 0:
			c.handleResponse(msg)
		}
	}

	if err := scanner.Err(); err != nil && !errors.Is(err, io.ErrClosedPipe) &&
		!errors.Is(err, os.ErrClosed) {
		slog.Warn("clitransport.rpc.read_failed", "err", err)

		return fmt.Errorf("read CLI RPC message: %w", err)
	}

	return nil
}

func (c *RPCClient) handleResponse(msg RPCEnvelope) {
	idKey := strings.Trim(strings.TrimSpace(string(msg.ID)), `"`)
	c.mu.Lock()
	pending, hasPending := c.pending[idKey]
	if hasPending {
		delete(c.pending, idKey)
		if pending.updates != nil {
			pending.updates.closeLocked(nil)
		}
	}

	c.mu.Unlock()

	if !hasPending {
		return
	}

	if msg.Error != nil {
		pending.reply <- rpcReply{
			result: nil,
			err:    msg.Error,
		}

		return
	}

	pending.reply <- rpcReply{result: msg.Result, err: nil}
}

func (c *RPCClient) removePending(idKey string) {
	c.mu.Lock()
	delete(c.pending, idKey)
	c.mu.Unlock()
}

func (c *RPCClient) failPending(err error) {
	c.mu.Lock()
	c.closed = true
	pending := c.pending
	c.pending = nil

	for _, updates := range c.subscriptions {
		updates.closeLocked(err)
	}

	c.mu.Unlock()

	for _, request := range pending {
		request.reply <- rpcReply{result: nil, err: err}
	}
}

func (c *RPCClient) callTyped(
	ctx context.Context,
	method string,
	params RPCParams,
	result RPCResult,
	updates *Subscription,
	consume func(message RPCEnvelope) error,
) error {
	body, err := EncodeParams(method, params)
	if err != nil {
		return err
	}

	raw, err := c.call(ctx, method, body, updates, consume)
	if err != nil {
		return err
	}

	return DecodeResult(method, raw, result)
}
