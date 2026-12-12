package bot

import "sync"

// scheduler is a fair, non-blocking job queue for the worker pool.
//
// Workers only ever receive jobs that are allowed to run right now: a chat
// already at its concurrency limit keeps its extra jobs in its own small
// pending list instead of parking a worker on a semaphore. When one of the
// chat's jobs finishes, its next pending job joins the back of the shared ready
// queue, so busy chats take turns with everyone else instead of starving them.
type scheduler struct {
	mu   sync.Mutex
	cond *sync.Cond

	maxPerChat   int // concurrent jobs per chat
	perChatQueue int // waiting jobs per chat beyond those running/ready
	capacity     int // total waiting jobs (ready + pending) across all chats

	queued int // ready + pending
	ready  []schedJob
	chats  map[int64]*chatState
	closed bool
}

type schedJob struct {
	chat int64
	run  func()
}

type chatState struct {
	active  int // running on a worker
	inReady int // sitting in the shared ready queue
	pending []func()
}

func newScheduler(maxPerChat, perChatQueue, capacity int) *scheduler {
	s := &scheduler{
		maxPerChat:   maxPerChat,
		perChatQueue: perChatQueue,
		capacity:     capacity,
		chats:        make(map[int64]*chatState),
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

// submit queues fn for chat without ever blocking. It returns false when the
// job was dropped because the chat's own queue or the global queue is full, or
// the scheduler is closed.
func (s *scheduler) submit(chat int64, fn func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.queued >= s.capacity {
		return false
	}
	st := s.chats[chat]
	if st == nil {
		st = &chatState{}
		s.chats[chat] = st
	}
	if st.active+st.inReady < s.maxPerChat {
		s.ready = append(s.ready, schedJob{chat: chat, run: fn})
		st.inReady++
		s.cond.Signal()
	} else {
		if len(st.pending) >= s.perChatQueue {
			return false
		}
		st.pending = append(st.pending, fn)
	}
	s.queued++
	return true
}

// next blocks until a runnable job is available, or returns false once the
// scheduler is closed. The caller must call done(job.chat) after running it.
func (s *scheduler) next() (schedJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.ready) == 0 && !s.closed {
		s.cond.Wait()
	}
	if s.closed {
		return schedJob{}, false
	}
	j := s.ready[0]
	s.ready[0] = schedJob{}
	s.ready = s.ready[1:]
	s.queued--
	st := s.chats[j.chat]
	st.inReady--
	st.active++
	return j, true
}

// done marks one of chat's jobs finished and promotes its next pending job.
func (s *scheduler) done(chat int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.chats[chat]
	if st == nil {
		return
	}
	st.active--
	if len(st.pending) > 0 && !s.closed {
		fn := st.pending[0]
		st.pending[0] = nil
		st.pending = st.pending[1:]
		s.ready = append(s.ready, schedJob{chat: chat, run: fn})
		st.inReady++
		s.cond.Signal()
	}
	if st.active == 0 && st.inReady == 0 && len(st.pending) == 0 {
		delete(s.chats, chat)
	}
}

// close stops handing out jobs and returns how many queued jobs were dropped.
// Jobs already running are unaffected.
func (s *scheduler) close() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0
	}
	s.closed = true
	dropped := s.queued
	s.ready = nil
	s.queued = 0
	for _, st := range s.chats {
		st.pending = nil
		st.inReady = 0
	}
	s.cond.Broadcast()
	return dropped
}
