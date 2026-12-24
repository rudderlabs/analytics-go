package analytics

import "sync"

// drop runs instead of run if a newer task takes this one's place.
type task struct{ run, drop func() }

type executor struct {
	queue    chan task
	mutex    sync.Mutex
	size     int
	cap      int
	parallel bool
}

func newExecutor(cap int, parallel bool) *executor {
	e := &executor{
		queue:    make(chan task, cap),
		cap:      cap,
		parallel: parallel,
	}
	go e.loop()
	return e
}

func (e *executor) do(t task) (ok bool) {
	e.mutex.Lock()

	if e.size != e.cap {
		e.queue <- t
		e.size++
		ok = true
	} else if !e.parallel {
		// Make room by dropping the oldest waiting task, not the running one.
		select {
		case oldest := <-e.queue:
			oldest.drop()
			e.queue <- t
			ok = true
		default:
		}
	}

	e.mutex.Unlock()
	return
}

func (e *executor) close() {
	close(e.queue)
}

func (e *executor) loop() {
	for t := range e.queue {
		if e.parallel {
			go e.run(t)
		} else {
			e.run(t)
		}
	}
}

func (e *executor) run(t task) {
	defer e.done()
	t.run()
}

func (e *executor) done() {
	e.mutex.Lock()
	e.size--
	e.mutex.Unlock()
}
