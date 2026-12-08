package purge

import (
	"context"
	"sync"
	"time"
)

// limiter admits at most limit runs at once and queues the rest in arrival
// order. A finishing run hands its slot straight to the next in line, so a
// newcomer cannot overtake the queue. A queued run that waits longer than
// maxWait is refused.
type limiter struct {
	limit   int
	maxWait time.Duration

	mu     sync.Mutex
	active int
	queue  []chan struct{}
}

func newLimiter(limit int, maxWait time.Duration) *limiter {
	return &limiter{limit: limit, maxWait: maxWait}
}

// leave removes a waiter that gave up. It reports false when the waiter had
// already been granted a slot, which the caller must then give back.
func (slots *limiter) leave(grant chan struct{}) bool {
	slots.mu.Lock()
	defer slots.mu.Unlock()

	for index, waiting := range slots.queue {
		if waiting == grant {
			slots.queue = append(slots.queue[:index], slots.queue[index+1:]...)

			return true
		}
	}

	return false
}

func (slots *limiter) acquire(ctx context.Context) error {
	slots.mu.Lock()
	if slots.active < slots.limit {
		slots.active++
		slots.mu.Unlock()

		return nil
	}

	grant := make(chan struct{})
	slots.queue = append(slots.queue, grant)
	slots.mu.Unlock()

	wait := time.NewTimer(slots.maxWait)
	defer wait.Stop()

	var refusal error
	select {
	case <-grant:
		return nil
	case <-wait.C:
		refusal = ErrQueueWait
	case <-ctx.Done():
		refusal = ctx.Err()
	}

	if !slots.leave(grant) {
		// The slot was handed over as this waiter gave up; pass it on.
		slots.release()
	}

	return refusal
}

func (slots *limiter) release() {
	slots.mu.Lock()
	defer slots.mu.Unlock()

	if len(slots.queue) == 0 {
		slots.active--

		return
	}

	next := slots.queue[0]
	slots.queue = slots.queue[1:]
	close(next)
}

// run does work inside a slot.
func (slots *limiter) run(ctx context.Context, work func() error) error {
	if err := slots.acquire(ctx); err != nil {
		return err
	}
	defer slots.release()

	return work()
}
