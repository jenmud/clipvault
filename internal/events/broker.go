// Package events fans library changes out to connected browsers.
package events

import "sync"

type Kind int

const (
	Added    Kind = iota // IDs holds new clip ids
	Updated              // IDs holds clips that have been analysed
	Kept                 // IDs holds clips that were marked, or unmarked, to be kept
	Removed              // IDs holds deleted clip ids
	Watched              // User has watched the clips in IDs, or all of them if there are none
	Status               // the Nest connection or a recording changed; the library did not
	Fetching             // fetching from Google has got further; the library did not change
	Refresh              // something big changed (purge, rescan): re-render everything
)

type Event struct {
	Kind Kind
	IDs  []int64
	User string // only for Watched
}

type Broker struct {
	mu   sync.Mutex
	subs map[chan Event]struct{}
}

func NewBroker() *Broker { return &Broker{subs: map[chan Event]struct{}{}} }

func (b *Broker) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 32)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}
}

// Publish never blocks: a subscriber whose buffer is full gets a Refresh instead.
func (b *Broker) Publish(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- e:
		default:
			// drain and ask for a full refresh so the client can't drift
			for len(ch) > 0 {
				<-ch
			}
			select {
			case ch <- Event{Kind: Refresh}:
			default:
			}
		}
	}
}
