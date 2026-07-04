// Package listeners stores Thing lifecycle event listeners.
package listeners

import (
	"context"
	"fmt"
	"reflect"
	"sync"

	log "github.com/burugo/thing/internal/logging"
)

// EventType identifies a lifecycle event.
type EventType string

// EventListener receives lifecycle events.
type EventListener func(ctx context.Context, eventType EventType, model interface{}, eventData interface{}) error

var state = struct {
	sync.RWMutex
	registry map[EventType][]EventListener
}{
	registry: make(map[EventType][]EventListener),
}

// Register adds a listener for an event type.
func Register(eventType EventType, listener EventListener) {
	state.Lock()
	defer state.Unlock()
	state.registry[eventType] = append(state.registry[eventType], listener)
}

// Unregister removes a listener for an event type.
func Unregister(eventType EventType, listenerToRemove EventListener) {
	state.Lock()
	defer state.Unlock()

	listeners, ok := state.registry[eventType]
	if !ok || len(listeners) == 0 {
		return
	}

	foundIndex := -1
	listenerToRemovePtr := reflect.ValueOf(listenerToRemove).Pointer()
	for i, listener := range listeners {
		if reflect.ValueOf(listener).Pointer() == listenerToRemovePtr {
			foundIndex = i
			break
		}
	}

	if foundIndex != -1 {
		state.registry[eventType] = append(listeners[:foundIndex], listeners[foundIndex+1:]...)
		return
	}
	log.Warnf("listener not found for event %s during unregister attempt", eventType)
}

// Reset clears all listeners.
func Reset() {
	state.Lock()
	defer state.Unlock()
	state.registry = make(map[EventType][]EventListener)
	log.Debugf("all event listeners have been reset")
}

// Trigger executes listeners for an event type.
func Trigger(ctx context.Context, eventType EventType, model interface{}, eventData interface{}, modelID func(interface{}) (int64, bool)) error {
	state.RLock()
	listeners, ok := state.registry[eventType]
	state.RUnlock()

	if !ok || len(listeners) == 0 {
		return nil
	}

	id := int64(-1)
	if modelID != nil {
		if resolvedID, ok := modelID(model); ok {
			id = resolvedID
		}
	}

	for _, listener := range listeners {
		if err := listener(ctx, eventType, model, eventData); err != nil {
			log.Errorf("listener failed for event %s on model %T(%d): %v", eventType, model, id, err)
			return fmt.Errorf("event listener for %s failed: %w", eventType, err)
		}
	}
	return nil
}
