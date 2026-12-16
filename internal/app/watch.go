package app

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	settleInterval = 100 * time.Millisecond
	// A file that never stops changing still refreshes after this many checks.
	maxUnsettledChecks = 8
)

// fileWatch decides when a file differs from the version last read.
type fileWatch struct {
	loaded, seen os.FileInfo
	unsettled    int
}

func sameVersion(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// read records the version about to be rendered. It is nil if the file is missing.
func (w *fileWatch) read(info os.FileInfo) { *w = fileWatch{loaded: info} }

// changed reports whether to reload. A new version must survive two checks so a
// save in progress is not rendered half-written. A missing file is not a change:
// it may be mid-replacement, and the current rendering is worth keeping.
func (w *fileWatch) changed(info os.FileInfo) bool {
	if info == nil || sameVersion(info, w.loaded) {
		w.seen, w.unsettled = nil, 0
		return false
	}
	w.unsettled++
	settled := sameVersion(info, w.seen)
	w.seen = info
	return settled || w.unsettled >= maxUnsettledChecks
}

func stat(path string) os.FileInfo {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	return info
}

// watcher asks the kernel to report changes to open documents. It watches the
// file itself for writes and its directory for the file being created or
// replaced. A nil watcher does nothing.
type watcher struct {
	kq     int
	notify func(id uint64)
	mu     sync.Mutex
	owners map[int]uint64
	files  map[uint64][]int
}

func newWatcher(notify func(uint64)) (*watcher, error) {
	kq, err := syscall.Kqueue()
	if err != nil {
		return nil, err
	}
	w := &watcher{kq: kq, notify: notify, owners: make(map[int]uint64), files: make(map[uint64][]int)}
	go w.listen()
	return w, nil
}

func (w *watcher) listen() {
	events := make([]syscall.Kevent_t, 16)
	for {
		n, err := syscall.Kevent(w.kq, nil, events, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return
		}
		for _, event := range events[:n] {
			w.mu.Lock()
			id, ok := w.owners[int(event.Ident)]
			w.mu.Unlock()
			if ok {
				w.notify(id)
			}
		}
	}
}

// arm watches whatever is at path now, replacing any earlier watch for id. Call
// it before reading the file, and again after a change, because a replaced file
// is a different one to the kernel.
func (w *watcher) arm(id uint64, path string) {
	if w == nil {
		return
	}
	var opened []int
	if fd, err := openForEvents(path); err == nil {
		opened = append(opened, fd)
	}
	// If the directory is gone too, wait for it to return to its parent.
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		fd, err := openForEvents(dir)
		if err == nil {
			opened = append(opened, fd)
		}
		if err != syscall.ENOENT || dir == filepath.Dir(dir) {
			break
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.release(id)
	w.files[id] = opened
	for _, fd := range opened {
		w.owners[fd] = id
		event := syscall.Kevent_t{Fflags: syscall.NOTE_WRITE | syscall.NOTE_EXTEND | syscall.NOTE_ATTRIB | syscall.NOTE_DELETE | syscall.NOTE_RENAME}
		syscall.SetKevent(&event, fd, syscall.EVFILT_VNODE, syscall.EV_ADD|syscall.EV_CLEAR)
		// A volume without event support still refreshes on focus and Command-R.
		_, _ = syscall.Kevent(w.kq, []syscall.Kevent_t{event}, nil, nil)
	}
}

func (w *watcher) forget(id uint64) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.release(id)
}

// release requires w.mu. Closing a descriptor also removes its kernel events.
func (w *watcher) release(id uint64) {
	for _, fd := range w.files[id] {
		delete(w.owners, fd)
		syscall.Close(fd)
	}
	delete(w.files, id)
}

func openForEvents(path string) (int, error) {
	// O_EVTONLY, absent from package syscall, does not keep a volume from ejecting.
	const eventOnly = 0x8000
	return syscall.Open(path, eventOnly|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
}

// touched schedules a check; a burst of notifications shares one.
func (a *App) touched(id uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if d := a.documents[id]; d != nil && !d.checking {
		d.checking = true
		time.AfterFunc(settleInterval, func() { a.check(id) })
	}
}

func (a *App) check(id uint64) {
	a.mu.Lock()
	d := a.documents[id]
	if d == nil {
		a.mu.Unlock()
		return
	}
	// Cleared first, so a notification from here on schedules another check.
	d.checking = false
	path := d.path
	a.mu.Unlock()
	// Without the lock: a stalled volume must not block the UI thread.
	a.watcher.arm(id, path)
	info := stat(path)
	a.mu.Lock()
	if a.documents[id] == nil {
		a.mu.Unlock()
		a.watcher.forget(id)
		return
	}
	// Never interrupt a render; compare with its result afterwards.
	again := d.rendering
	if !d.rendering {
		if d.watch.changed(info) {
			d.quiet = true
			a.startRender(d)
		} else {
			again = d.watch.seen != nil
		}
	}
	a.mu.Unlock()
	if again {
		a.touched(id)
	}
}
