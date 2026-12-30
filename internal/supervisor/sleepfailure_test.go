package supervisor

import (
	"errors"
	"testing"
)

// A server that a reload took away needs no sleep: that is no failure.
func TestSleepFailure(t *testing.T) {
	for _, err := range []error{nil, ErrUnknownServer, ErrStopped, ErrServerRemoved} {
		if got := sleepFailure(err); got != nil {
			t.Errorf("sleepFailure(%v) = %v, want nil", err, got)
		}
	}
	if got := sleepFailure(errBoom); !errors.Is(got, errBoom) {
		t.Errorf("sleepFailure(%v) = %v, want it kept", errBoom, got)
	}
}
