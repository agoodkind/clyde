package provider

import "goodkind.io/clyde/internal/adapter/resolver"

// NativeExecution pairs the provider's prepared operation with the metadata
// the adapter needs for logging and response delivery.
type NativeExecution struct {
	Run      Execution
	Resolved resolver.ResolvedRequest
	Model    string
	Stream   bool
}

// MessageInputError distinguishes malformed JSON from invalid message content.
type MessageInputError struct {
	Cause       error
	InvalidJSON bool
}

// Error returns the input validation failure.
//
// The adapter uses this text in the listener's error response.
//
// Example output
//
//	messages is required
func (e *MessageInputError) Error() string { return e.Cause.Error() }

// Unwrap exposes the original validation error.
//
// Callers can inspect a JSON decoder failure before choosing the response.
//
// Example cause
//
//	unexpected end of JSON input
func (e *MessageInputError) Unwrap() error { return e.Cause }
