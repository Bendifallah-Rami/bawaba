package cache

import "sync"

// Flight is a request that is being answered right now.
type Flight struct {
	Done   chan struct{} // closed at the end
	Answer *Answer       // read it only after Done. nil = nothing to share
}

// Flights merges identical simultaneous requests: the first one asks the model
// and the others wait for its answer. The zero value is ready to use.
type Flights struct {
	mu      sync.Mutex
	running map[string]*Flight
}

// Join returns the running flight for this key. If there is none, it starts one
// and the caller is the leader, who must call Finish.
func (f *Flights) Join(key string) (flight *Flight, leader bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if flight, ok := f.running[key]; ok {
		return flight, false
	}
	if f.running == nil {
		f.running = make(map[string]*Flight)
	}
	flight = &Flight{Done: make(chan struct{})}
	f.running[key] = flight
	return flight, true
}

// Finish gives the answer to everyone who waits.
func (f *Flights) Finish(key string, answer *Answer) {
	f.mu.Lock()
	defer f.mu.Unlock()

	flight := f.running[key]
	delete(f.running, key)
	flight.Answer = answer
	close(flight.Done)
}
