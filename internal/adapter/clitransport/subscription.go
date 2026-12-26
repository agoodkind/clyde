package clitransport

import (
	"context"
	"errors"
	"log/slog"
)

const rpcEventLimit = 128

var (
	errRPCOverflow     = errors.New("CLI RPC event queue full")
	errRPCSubscription = errors.New("CLI RPC subscription needs a unique nonempty key")
	errRPCUnexpected   = errors.New("CLI RPC message has no handler")
)

// Subscription delivers ordered events for one active request.
type Subscription struct {
	client  *RPCClient
	key     string
	events  chan RPCEnvelope
	failure error
}

// Subscribe reserves a bounded notification queue for one routing key.
//
// Queues operate independently. A full queue fails its request explicitly.
//
//   - A second subscription to the same key returns an error.
//   - Closing the subscription releases the key.
func (c *RPCClient) Subscribe(key string) (*Subscription, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errRPCClosed
	}

	if key == "" || c.subscriptions[key] != nil {
		return nil, errRPCSubscription
	}

	sub := &Subscription{
		client:  c,
		key:     key,
		events:  make(chan RPCEnvelope, rpcEventLimit),
		failure: nil,
	}
	c.subscriptions[key] = sub

	return sub, nil
}

// Events returns this subscription's messages in arrival order.
//
// Check Err when the queue closes.
//
//   - Each event includes the original method and parameters.
func (s *Subscription) Events() <-chan RPCEnvelope { return s.events }

// Err reports why the subscription ended.
//
// A reader can process queued messages before checking the error.
//
//   - An overloaded consumer receives "CLI RPC event queue full".
func (s *Subscription) Err() error {
	s.client.mu.Lock()
	defer s.client.mu.Unlock()

	return s.failure
}

// Close stops delivery and releases the routing key.
//
// Closing an already failed subscription preserves its error.
//
//   - A successful close leaves Err nil.
func (s *Subscription) Close() {
	s.client.mu.Lock()
	defer s.client.mu.Unlock()
	s.closeLocked(nil)
}

func (s *Subscription) closeLocked(failure error) {
	if s.client.subscriptions[s.key] != s {
		return
	}

	delete(s.client.subscriptions, s.key)
	s.failure = failure
	close(s.events)
}

func (s *Subscription) drain(ctx context.Context, consume func(message RPCEnvelope) error) error {
	for {
		select {
		case <-ctx.Done():
			return rpcCancellation(ctx, "updates")
		case event, ok := <-s.events:
			if !ok {
				return s.Err()
			}

			if err := consume(event); err != nil {
				return err
			}
		}
	}
}

func (c *RPCClient) dispatch(message RPCEnvelope, route func(message RPCEnvelope) string) error {
	if route != nil {
		if key := route(message); key != "" {
			c.publish(key, message)

			return nil
		}
	}

	select {
	case c.controls <- message:
		return nil
	default:
		slog.Error("clitransport.rpc.control_overflow", "err", errRPCOverflow)

		return errRPCOverflow
	}
}

func (c *RPCClient) publish(key string, message RPCEnvelope) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A worker can still report events after the caller canceled its turn.
	sub := c.subscriptions[key]
	if sub == nil {
		return
	}

	select {
	case sub.events <- message:
	default:
		sub.closeLocked(errRPCOverflow)
	}
}

func (c *RPCClient) startControls(handle func(client *RPCClient, message RPCEnvelope)) {
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("clitransport.rpc.handler_panic", "err", errRPCPanic)
				c.shutdown(errRPCPanic)
			}
		}()

		for {
			select {
			case <-c.done:
				return
			case message := <-c.controls:
				if handle == nil {
					c.shutdown(errRPCUnexpected)

					return
				}

				handle(c, message)
			}
		}
	}()
}
