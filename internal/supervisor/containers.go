package supervisor

import (
	"context"
	"slices"
	"sync"
)

// containerUse says who uses the containers of servers with "wake". A
// session claims its containers before its wake starts and releases them when
// it ends; a container that MCPortal started is stopped with the last session
// that uses it. It covers the whole supervisor, because a reload can move a
// container from one server to another. It is safe for concurrent use.
type containerUse struct {
	mu       sync.Mutex
	users    map[string]int             // sessions, also those still waking
	started  map[string]bool            // started by MCPortal and not stopped since
	stopping map[string]<-chan struct{} // closed when the last stop has finished
}

func newContainerUse() *containerUse {
	return &containerUse{users: map[string]int{}, started: map[string]bool{}, stopping: map[string]<-chan struct{}{}}
}

// claim registers a session as a user of names. It returns the stops in
// progress that the session has to wait for, so that it never adopts a
// container that is stopping.
func (u *containerUse) claim(names []string) []<-chan struct{} {
	u.mu.Lock()
	defer u.mu.Unlock()
	var stops []<-chan struct{}
	for _, name := range names {
		u.users[name]++
		if done, ok := u.stopping[name]; ok {
			stops = append(stops, done)
		}
	}
	return stops
}

// markStarted records that MCPortal started names. The caller still has its
// claim on them.
func (u *containerUse) markStarted(names []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, name := range names {
		u.started[name] = true
	}
}

// release ends a claim. It returns the containers that the caller now has to
// stop, in reverse order of names; done is closed when it has.
func (u *containerUse) release(names []string, done <-chan struct{}) []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var stop []string
	for _, name := range slices.Backward(names) {
		u.users[name]--
		if u.users[name] > 0 {
			continue
		}
		delete(u.users, name)
		if u.started[name] {
			delete(u.started, name)
			u.stopping[name] = done
			stop = append(stop, name)
		}
	}
	return stop
}

// pending returns the channels that are not closed yet, in a new slice.
func pending(chans []<-chan struct{}) []<-chan struct{} {
	var out []<-chan struct{}
	for _, c := range chans {
		select {
		case <-c:
		default:
			out = append(out, c)
		}
	}
	return out
}

// waitAll waits until every channel is closed. It fails if ctx has ended, also
// when that happened together with the last close.
func waitAll(ctx context.Context, chans []<-chan struct{}) error {
	for _, c := range chans {
		select {
		case <-c:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return ctx.Err()
}
