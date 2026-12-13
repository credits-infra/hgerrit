package runner

import (
	"sync"
	"time"
)

const (
	EventLog       = "log"
	EventState     = "state"
	EventVote      = "vote"
	EventThread    = "thread"
	EventPatchset  = "patchset"
	EventRunStatus = "run_status"
)

// Event represents a typed real-time event published per change.
type Event struct {
	ChangeID string    `json:"change_id"`
	Type     string    `json:"type"`
	Actor    string    `json:"actor,omitempty"`
	Patchset int       `json:"patchset,omitempty"`
	Data     any       `json:"data,omitempty"`
	Time     time.Time `json:"time"`
}

// Broker fans out change-scoped events to active SSE and wait_for_triage subscribers.
type Broker struct {
	mu        sync.RWMutex
	subs      map[string]map[chan Event]struct{}
	onPublish func(Event)
}

// NewBroker constructs an event broker.
func NewBroker() *Broker {
	return &Broker{
		subs: make(map[string]map[chan Event]struct{}),
	}
}

// SetOnPublish registers an optional hook invoked whenever an event is published.
func (b *Broker) SetOnPublish(fn func(Event)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.onPublish = fn
	b.mu.Unlock()
}

// SubscriberCount returns the total number of active change subscribers.
func (b *Broker) SubscriberCount() int {
	if b == nil {
		return 0
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	total := 0
	for _, set := range b.subs {
		total += len(set)
	}
	return total
}

// Subscribe registers a listener for changeID and returns a channel plus an unsubscribe func.
func (b *Broker) Subscribe(changeID string) (<-chan Event, func()) {
	ch := make(chan Event, 128)
	b.mu.Lock()
	if b.subs[changeID] == nil {
		b.subs[changeID] = make(map[chan Event]struct{})
	}
	b.subs[changeID][ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			if set, ok := b.subs[changeID]; ok {
				delete(set, ch)
				if len(set) == 0 {
					delete(b.subs, changeID)
				}
			}
			close(ch)
			b.mu.Unlock()
		})
	}
	return ch, unsub
}

// Publish broadcasts an event to all subscribers of ev.ChangeID without blocking.
func (b *Broker) Publish(ev Event) {
	if b == nil {
		return
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	b.mu.RLock()
	set := b.subs[ev.ChangeID]
	onPub := b.onPublish
	for ch := range set {
		select {
		case ch <- ev:
		default:
			// Drop if subscriber buffer is saturated to avoid stalling subprocess output.
		}
	}
	b.mu.RUnlock()

	if onPub != nil {
		onPub(ev)
	}
}
