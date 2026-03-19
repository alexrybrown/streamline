// Package kafkatest provides shared test doubles for Kafka publisher interfaces.
package kafkatest

import (
	"context"
	"sync"
)

// PublishCall records the arguments of a single Publish invocation.
type PublishCall struct {
	Key   string
	Value []byte
}

// SpyPublisher records Publish calls and optionally delegates to a configurable
// function for error injection. It tracks whether Close has been called.
//
// All three publisher interfaces (encoder, packager, manager) share the same
// shape — Publish(ctx, key, value) + Close() — so a single spy serves all.
type SpyPublisher struct {
	// PublishFunc, when non-nil, is called on every Publish invocation.
	// Use this to inject errors or custom behavior.
	PublishFunc func(ctx context.Context, key string, value []byte) error

	mu     sync.Mutex
	calls  []PublishCall
	closed bool
}

// Publish records the call and delegates to PublishFunc if set.
func (spy *SpyPublisher) Publish(ctx context.Context, key string, value []byte) error {
	spy.mu.Lock()
	defer spy.mu.Unlock()
	spy.calls = append(spy.calls, PublishCall{Key: key, Value: value})
	if spy.PublishFunc != nil {
		return spy.PublishFunc(ctx, key, value)
	}
	return nil
}

// Close marks the publisher as closed.
func (spy *SpyPublisher) Close() {
	spy.mu.Lock()
	defer spy.mu.Unlock()
	spy.closed = true
}

// Calls returns a thread-safe copy of all recorded publish calls.
func (spy *SpyPublisher) Calls() []PublishCall {
	spy.mu.Lock()
	defer spy.mu.Unlock()
	result := make([]PublishCall, len(spy.calls))
	copy(result, spy.calls)
	return result
}

// Closed returns whether Close has been called.
func (spy *SpyPublisher) Closed() bool {
	spy.mu.Lock()
	defer spy.mu.Unlock()
	return spy.closed
}

// Clear resets all recorded calls and the closed flag.
func (spy *SpyPublisher) Clear() {
	spy.mu.Lock()
	defer spy.mu.Unlock()
	spy.calls = nil
	spy.closed = false
}
