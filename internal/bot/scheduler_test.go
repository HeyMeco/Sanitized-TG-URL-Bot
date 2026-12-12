package bot

import (
	"sync"
	"testing"
	"time"
)

// runWorkers starts n workers draining s and returns a stop func.
func runWorkers(s *scheduler, n int) func() {
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				j, ok := s.next()
				if !ok {
					return
				}
				j.run()
				s.done(j.chat)
			}
		}()
	}
	return func() { s.close(); wg.Wait() }
}

// A chat flooding the bot must not tie up workers waiting on its own limit:
// other chats still get served while the busy chat's jobs are blocked.
func TestSchedulerBusyChatDoesNotStallOthers(t *testing.T) {
	s := newScheduler(2, 16, 128)
	stop := runWorkers(s, 4)
	defer stop()

	release := make(chan struct{})
	for i := 0; i < 10; i++ {
		if !s.submit(1, func() { <-release }) {
			t.Fatalf("busy chat job %d rejected", i)
		}
	}

	served := make(chan int64, 2)
	for _, chat := range []int64{2, 3} {
		chat := chat
		s.submit(chat, func() { served <- chat })
	}
	for i := 0; i < 2; i++ {
		select {
		case <-served:
		case <-time.After(2 * time.Second):
			t.Fatal("other chats stalled behind a busy chat")
		}
	}
	close(release)
}

func TestSchedulerLimitsConcurrencyPerChat(t *testing.T) {
	s := newScheduler(2, 16, 128)
	stop := runWorkers(s, 8)
	defer stop()

	var mu sync.Mutex
	running, peak := 0, 0
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		s.submit(7, func() {
			defer wg.Done()
			mu.Lock()
			running++
			if running > peak {
				peak = running
			}
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			running--
			mu.Unlock()
		})
	}
	wg.Wait()
	if peak > 2 {
		t.Fatalf("chat ran %d jobs at once, limit is 2", peak)
	}
}

func TestSchedulerDropsWhenChatQueueFull(t *testing.T) {
	s := newScheduler(1, 2, 128) // no workers: nothing drains
	for i := 0; i < 3; i++ {     // 1 ready + 2 pending
		if !s.submit(1, func() {}) {
			t.Fatalf("job %d unexpectedly dropped", i)
		}
	}
	if s.submit(1, func() {}) {
		t.Fatal("expected drop once the chat's queue is full")
	}
	if !s.submit(2, func() {}) {
		t.Fatal("a full chat queue must not block other chats")
	}
	if got := s.close(); got != 4 {
		t.Fatalf("close dropped %d queued jobs, want 4", got)
	}
	if s.submit(3, func() {}) {
		t.Fatal("submit after close must fail")
	}
}

func TestSchedulerGlobalCapacity(t *testing.T) {
	s := newScheduler(1, 16, 3)
	for chat := int64(0); chat < 3; chat++ {
		if !s.submit(chat, func() {}) {
			t.Fatalf("chat %d rejected below capacity", chat)
		}
	}
	if s.submit(99, func() {}) {
		t.Fatal("expected drop at global capacity")
	}
}

// After a busy chat's job finishes, its next job goes to the back of the line,
// so other chats queued meanwhile run first.
func TestSchedulerRoundRobin(t *testing.T) {
	s := newScheduler(1, 16, 128)
	var order []int64
	rec := func(c int64) func() { return func() { order = append(order, c) } }
	s.submit(1, rec(1))
	s.submit(1, rec(1))
	s.submit(1, rec(1))
	s.submit(2, rec(2))

	for i := 0; i < 4; i++ { // single worker, run inline
		j, ok := s.next()
		if !ok {
			t.Fatal("scheduler closed early")
		}
		j.run()
		s.done(j.chat)
	}
	want := []int64{1, 2, 1, 1}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
	if len(s.chats) != 0 {
		t.Fatalf("idle chats not cleaned up: %d left", len(s.chats))
	}
}
