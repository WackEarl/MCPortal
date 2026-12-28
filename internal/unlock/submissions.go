package unlock

import (
	"context"
	"sync"
	"time"
)

// stopRecordTimeout is what a submission still gets when the service stops: the
// approval service may have answered at that moment, and a run that is not
// recorded would stay open there without MCPortal knowing about it.
const stopRecordTimeout = time.Second

// submissions tracks the running submissions. They do not end with the bot's
// request, so they need another end: that of the service. The zero value is
// ready to use.
type submissions struct {
	mu      sync.Mutex
	stopped bool
	running map[*submissionEnd]struct{}
	wg      sync.WaitGroup
}

// submissionEnd ends the two contexts of a submission.
type submissionEnd struct{ ask, record context.CancelFunc }

// begin registers a submission, which calls end when it is over. ask is the
// context of the request to the approval service and ends when the service
// stops; record is for the database and ends stopRecordTimeout later. Neither
// ends with ctx. ok is false when the service has stopped.
func (s *submissions) begin(ctx context.Context) (ask, record context.Context, end func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil, nil, nil, false
	}
	e := &submissionEnd{}
	record, e.record = context.WithCancel(context.WithoutCancel(ctx))
	ask, e.ask = context.WithCancel(record)
	if s.running == nil {
		s.running = map[*submissionEnd]struct{}{}
	}
	s.running[e] = struct{}{}
	s.wg.Add(1)
	return ask, record, func() {
		s.mu.Lock()
		delete(s.running, e)
		s.mu.Unlock()
		e.record() // and with it ask
		s.wg.Done()
	}, true
}

// stop refuses new submissions and ends the running ones.
func (s *submissions) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	for e := range s.running {
		e.ask()
		time.AfterFunc(stopRecordTimeout, e.record)
	}
}

// wait waits for the submissions that were running when stop was called.
func (s *submissions) wait() { s.wg.Wait() }
