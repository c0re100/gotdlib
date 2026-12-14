package client

import (
	"slices"
	"sync"
	"time"
)

var pendingUpdateTypes sync.Map // TDLib type name -> struct{}

// SetPendingUpdateType selects updates to retain while no listener is registered.
func SetPendingUpdateType(updates ...Type) {
	for _, update := range updates {
		pendingUpdateTypes.Store(update.GetType(), struct{}{})
	}
}

type listenerStore struct {
	mu        sync.Mutex
	listeners []*Listener
	pending   []Type
}

func (store *listenerStore) add(listener *Listener) {
	store.mu.Lock()
	defer store.mu.Unlock()

	listener.store = store
	listener.done = make(chan struct{})
	store.listeners = append(store.listeners, listener)

	// Claim matching updates under the same lock used for live delivery.
	// A new listener may be unbuffered, so replay must not block registration.
	var replay []Type
	store.pending = slices.DeleteFunc(store.pending, func(update Type) bool {
		if !listener.matches(update) {
			return false
		}
		replay = append(replay, update)
		return true
	})
	if len(store.pending) == 0 {
		store.pending = nil
	}

	if len(replay) > 0 {
		listener.ready = make(chan struct{})
		go func() {
			defer close(listener.ready)
			for _, update := range replay {
				if !listener.send(update) {
					return
				}
			}
		}()
	}
}

func (store *listenerStore) remove(listener *Listener) {
	store.mu.Lock()
	defer store.mu.Unlock()

	store.listeners = slices.DeleteFunc(store.listeners, func(l *Listener) bool {
		return l == listener
	})
}

func (store *listenerStore) dispatch(update Type) {
	store.mu.Lock()
	if len(store.listeners) == 0 {
		if _, ok := pendingUpdateTypes.Load(update.GetType()); ok {
			store.pending = append(store.pending, update)
		}
		store.mu.Unlock()
		return
	}

	listeners := slices.Clone(store.listeners)
	store.mu.Unlock()

	for _, listener := range listeners {
		if !listener.matches(update) {
			continue
		}

		// Preserve the delay for filtered success events. Confirmation matching
		// happens separately and never depends on this timer.
		if listener.Filter != nil && update.GetType() == TypeUpdateMessageSendSucceeded {
			time.AfterFunc(5*time.Millisecond, func() { listener.deliver(update) })
		} else {
			listener.deliver(update)
		}
	}
}

type Listener struct {
	store  *listenerStore
	done   chan struct{}
	ready  chan struct{}
	once   sync.Once
	sendMu sync.RWMutex

	Updates    chan Type
	RawUpdates chan Type
	Filter     Type
}

func (listener *Listener) matches(update Type) bool {
	return listener.Filter == nil || listener.Filter.GetType() == update.GetType()
}

func (listener *Listener) deliver(update Type) {
	if listener.ready != nil {
		select {
		case <-listener.ready:
		case <-listener.done:
			return
		}
	}

	listener.send(update)
}

func (listener *Listener) send(update Type) bool {
	listener.sendMu.RLock()
	defer listener.sendMu.RUnlock()

	if !listener.IsActive() {
		return false
	}

	channel := listener.Updates
	if channel == nil {
		channel = listener.RawUpdates
	}

	select {
	case channel <- update:
		return true
	case <-listener.done:
		return false
	}
}

func (listener *Listener) Close() {
	listener.once.Do(func() {
		if listener.store != nil {
			listener.store.remove(listener)
			// Cancel blocked sends before waiting for exclusive channel access.
			close(listener.done)
		}

		listener.sendMu.Lock()
		defer listener.sendMu.Unlock()

		if listener.Updates != nil {
			close(listener.Updates)
		}
		if listener.RawUpdates != nil {
			close(listener.RawUpdates)
		}
	})
}

func (listener *Listener) IsActive() bool {
	if listener.done == nil {
		return false
	}
	select {
	case <-listener.done:
		return false
	default:
		return true
	}
}
