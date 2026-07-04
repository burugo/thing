package thing

import (
	"context"

	"github.com/burugo/thing/internal/listeners"
)

// --- Event System ---

// EventType defines the type for lifecycle events.
type EventType = listeners.EventType

// Standard lifecycle event types
const (
	EventTypeBeforeSave       EventType = "BeforeSave"
	EventTypeAfterSave        EventType = "AfterSave"
	EventTypeBeforeCreate     EventType = "BeforeCreate"
	EventTypeAfterCreate      EventType = "AfterCreate"
	EventTypeBeforeDelete     EventType = "BeforeDelete"
	EventTypeAfterDelete      EventType = "AfterDelete"
	EventTypeBeforeSoftDelete EventType = "BeforeSoftDelete"
	EventTypeAfterSoftDelete  EventType = "AfterSoftDelete"
)

// EventListener defines the signature for functions that can listen to events.
type EventListener = listeners.EventListener

// RegisterListener adds a listener function for a specific event type.
func RegisterListener(eventType EventType, listener EventListener) {
	listeners.Register(eventType, listener)
}

// UnregisterListener removes a specific listener function for a specific event type.
// It compares function pointers to find the listener to remove.
func UnregisterListener(eventType EventType, listenerToRemove EventListener) {
	listeners.Unregister(eventType, listenerToRemove)
}

// triggerEvent executes all registered listeners for a given event type.
// Model is passed as interface{}.
func triggerEvent(ctx context.Context, eventType EventType, model interface{}, eventData interface{}) error {
	return listeners.Trigger(ctx, eventType, model, eventData, func(candidate interface{}) (int64, bool) {
		m, ok := candidate.(Model)
		if !ok {
			return 0, false
		}
		return m.GetID(), true
	})
}
