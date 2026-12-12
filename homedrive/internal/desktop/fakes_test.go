package desktop

import (
	"context"
	"sync"
)

// fakeMount records the order of lifecycle calls so tests can assert that
// uploads are flushed BEFORE the unmount (rclone v1.76.0 does not do that
// itself: nothing in cmd/ drains the VFS write-back queue).
type fakeMount struct {
	mu    sync.Mutex
	calls []string

	states        []FlushState // FlushState results, one per call; the last repeats
	stateCalls    int          // FlushState calls so far
	unmountErrs   []error      // consumed one per Unmount call
	lazyErr       error        // LazyUnmount result
	done          chan error   // Done()
	closeDoneOnUm bool         // Unmount ends the server loop
}

func newFakeMount() *fakeMount {
	return &fakeMount{done: make(chan error, 1), closeDoneOnUm: true}
}

func (f *fakeMount) rec(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeMount) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// FlushState records "flush" once, on the first query, so tests can assert
// that the flush check precedes the unmount.
func (f *fakeMount) FlushState() FlushState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stateCalls == 0 {
		f.calls = append(f.calls, "flush")
	}
	i := f.stateCalls
	f.stateCalls++
	if len(f.states) == 0 {
		return FlushState{}
	}
	if i >= len(f.states) {
		i = len(f.states) - 1
	}
	return f.states[i]
}

func (f *fakeMount) Unmount() error {
	f.rec("unmount")
	f.mu.Lock()
	var err error
	if len(f.unmountErrs) > 0 {
		err = f.unmountErrs[0]
		f.unmountErrs = f.unmountErrs[1:]
	}
	f.mu.Unlock()
	if err == nil && f.closeDoneOnUm {
		f.done <- nil
	}
	return err
}

func (f *fakeMount) LazyUnmount() error {
	f.rec("lazy")
	if f.lazyErr == nil && f.closeDoneOnUm {
		f.done <- nil
	}
	return f.lazyErr
}

func (f *fakeMount) Close()             { f.rec("close") }
func (f *fakeMount) Done() <-chan error { return f.done }

// fakeMounter returns a fixed fakeMount and records the Spec it was given.
type fakeMounter struct {
	m    *fakeMount
	err  error
	spec Spec
}

func (f *fakeMounter) Mount(_ context.Context, spec Spec) (Mount, error) {
	f.spec = spec
	if f.err != nil {
		return nil, f.err
	}
	return f.m, nil
}

type fakeNotifier struct {
	mu     sync.Mutex
	events []string
}

func (n *fakeNotifier) Ready() error    { n.add("ready"); return nil }
func (n *fakeNotifier) Stopping() error { n.add("stopping"); return nil }
func (n *fakeNotifier) add(s string) {
	n.mu.Lock()
	n.events = append(n.events, s)
	n.mu.Unlock()
}
func (n *fakeNotifier) Events() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.events...)
}
