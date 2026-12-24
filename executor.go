package analytics

import "sync"

type executor struct {
	queue    chan func()
	mutex    sync.Mutex
	size     int
	cap      int
	parallel bool
}

func newExecutor(cap int, parallel bool) *executor {
	e := &executor{
		queue:    make(chan func(), cap),
		cap:      cap,
		parallel: parallel,
	}
	go e.loop()
	return e
}

func (e *executor) do(task func()) (ok bool) {
	e.mutex.Lock()

	if e.size != e.cap {
		e.queue <- task
		e.size++
		ok = true
	}

	e.mutex.Unlock()
	return
}

func (e *executor) close() {
	close(e.queue)
}

func (e *executor) loop() {
	for task := range e.queue {
		if e.parallel {
			go e.run(task)
		} else {
			e.run(task)
		}
	}
}

func (e *executor) run(task func()) {
	defer e.done()
	task()
}

func (e *executor) done() {
	e.mutex.Lock()
	e.size--
	e.mutex.Unlock()
}
