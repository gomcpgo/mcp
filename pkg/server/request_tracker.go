package server

import (
	"context"
	"sync"
)

// requestTracker tracks in-flight requests so that inbound
// notifications/cancelled messages can cancel the matching handler's context
// and so that handleRequest can suppress responses for cancelled requests.
//
// Keys are the request IDs normalized via trackerKey. JSON-RPC allows string
// or number IDs.
type requestTracker struct {
	mu      sync.Mutex
	entries map[string]*trackerEntry

	// finished gets a value each time a request is unregistered, so that
	// the wait at the end of a connection can look again.
	finished chan struct{}
}

type trackerEntry struct {
	cancel    context.CancelFunc
	cancelled bool
}

func newRequestTracker() *requestTracker {
	return &requestTracker{
		entries:  make(map[string]*trackerEntry),
		finished: make(chan struct{}, 1),
	}
}

// register derives a cancellable context from parent and stores the cancel
// func against id so a later cancel(id) can fire it. Returns the ctx the
// handler should use and the cancel func the caller must invoke on return
// (via defer) so the tracker entry is cleaned up.
func (t *requestTracker) register(parent context.Context, id interface{}) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries[trackerKey(id)] = &trackerEntry{cancel: cancel}
	return ctx, cancel
}

// cancel fires the cancel func for id if one is tracked and flags the entry
// as cancelled so handleRequest can suppress the response when the handler
// eventually returns. Returns true if a tracked entry was cancelled.
func (t *requestTracker) cancel(id interface{}) bool {
	t.mu.Lock()
	entry, ok := t.entries[trackerKey(id)]
	if !ok {
		t.mu.Unlock()
		return false
	}
	entry.cancelled = true
	cancelFn := entry.cancel
	t.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	return true
}

// wasCancelled reports whether id was marked cancelled. Intended to be called
// after the handler returns to decide if the response should be suppressed.
func (t *requestTracker) wasCancelled(id interface{}) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[trackerKey(id)]
	if !ok {
		return false
	}
	return entry.cancelled
}

// unregister removes id from the tracker. Called after the handler returns
// so the map does not grow unbounded.
func (t *requestTracker) unregister(id interface{}) {
	t.mu.Lock()
	delete(t.entries, trackerKey(id))
	t.mu.Unlock()

	select {
	case t.finished <- struct{}{}:
	default:
	}
}

// awaited is the number of running requests whose answer the client still
// waits for: the ones that are not cancelled.
func (t *requestTracker) awaited() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, entry := range t.entries {
		if !entry.cancelled {
			n++
		}
	}
	return n
}
