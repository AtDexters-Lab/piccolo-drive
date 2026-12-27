package share

import "sync"

// rounds makes what was written survive a power cut. A disk needs a moment for
// that, so everybody who waits for it at the same time shares one round.
type rounds struct {
	sync func() error

	mu   sync.Mutex
	next *round // has not begun, so it covers all that was written until now
	busy bool
}

type round struct {
	done chan struct{}
	err  error
}

// settle returns when everything written before is safe.
func (r *rounds) settle() error {
	r.mu.Lock()
	x := r.next
	if x == nil {
		x = &round{done: make(chan struct{})}
		r.next = x
		if !r.busy {
			r.busy = true
			go r.run()
		}
	}
	r.mu.Unlock()
	<-x.done
	return x.err
}

func (r *rounds) run() {
	for {
		r.mu.Lock()
		x := r.next
		r.next = nil
		if x == nil {
			r.busy = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
		x.err = r.sync()
		close(x.done)
	}
}
