// Package events pushes live updates to the user's open browser tabs over SSE.
package events

import "sync"

// Event becomes one SSE message: "event: <Name>\ndata: <Data as JSON>\n\n".
type Event struct {
	Name string
	Data any
}

// Broker fans events out to every open stream of a user.
// shortcut: in-memory, so it works with one API instance only; use Postgres LISTEN/NOTIFY or Redis pub/sub when running several.
type Broker struct {
	mu   sync.Mutex
	subs map[int64]map[chan Event]struct{} // userID -> open streams
	done chan struct{}                     // closed on shutdown
}

func NewBroker() *Broker {
	return &Broker{subs: map[int64]map[chan Event]struct{}{}, done: make(chan struct{})}
}

// Subscribe registers a stream. Call the returned func when the stream ends.
func (b *Broker) Subscribe(userID int64) (<-chan Event, func()) {
	ch := make(chan Event, 16)

	b.mu.Lock()
	if b.subs[userID] == nil {
		b.subs[userID] = map[chan Event]struct{}{}
	}
	b.subs[userID][ch] = struct{}{}
	b.mu.Unlock()

	return ch, func() {
		b.mu.Lock()
		delete(b.subs[userID], ch)
		if len(b.subs[userID]) == 0 {
			delete(b.subs, userID)
		}
		b.mu.Unlock()
	}
}

// Publish never blocks: a stream whose buffer is full misses the event.
// That's fine, the client reloads balances on every event and on reconnect anyway.
func (b *Broker) Publish(userID int64, e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs[userID] {
		select {
		case ch <- e:
		default:
		}
	}
}

// Close ends all streams. server.Shutdown waits for open requests, and a stream never ends by itself.
func (b *Broker) Close() { close(b.done) }
