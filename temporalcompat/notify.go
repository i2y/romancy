package temporalcompat

import "sync"

// broadcast wakes the waiters of this process when what they wait for
// changed here. A waiter takes changed() before it reads, so that a change
// after the read wakes it; changes of another process reach it at its next
// poll.
type broadcast struct {
	mu sync.Mutex
	ch chan struct{}
}

func (b *broadcast) changed() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch == nil {
		b.ch = make(chan struct{})
	}
	return b.ch
}

func (b *broadcast) notify() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch != nil {
		close(b.ch)
		b.ch = nil
	}
}
