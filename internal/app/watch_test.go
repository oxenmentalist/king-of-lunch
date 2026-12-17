package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileWatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.md")
	clock := time.Now().Add(-time.Hour)
	save := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(time.Second)
		if err := os.Chtimes(name, clock, clock); err != nil {
			t.Fatal(err)
		}
	}
	var w fileWatch
	expect := func(step string, want bool) {
		t.Helper()
		if got := w.changed(stat(path)); got != want {
			t.Fatalf("%s: changed = %t, want %t", step, got, want)
		}
	}

	save(path, "one")
	w.read(stat(path))
	expect("unchanged", false)

	save(path, "two") // Same size, so only the modification time differs.
	expect("first sight of an edit", false)
	expect("settled edit", true)
	w.read(stat(path))
	expect("after reload", false)

	save(path, "")
	expect("truncated by a save in progress", false)
	save(path, "three")
	expect("save completed", false)
	expect("settled save", true)
	w.read(stat(path))

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	expect("deleted", false)
	expect("still deleted", false)
	save(path+".tmp", "three")
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
	expect("replaced", false)
	expect("settled replacement", true)

	w.read(nil)
	expect("file appears after a failed open", false)
	expect("settled appearance", true)

	w.read(stat(path))
	for i := 1; i < maxUnsettledChecks; i++ {
		save(path, "streaming")
		expect("continuous writes", false)
	}
	save(path, "streaming")
	expect("continuous writes eventually refresh", true)
}

func TestWatcherReportsChanges(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "notes")
	path := filepath.Join(dir, "notes.md")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(name string) {
		t.Helper()
		f, err := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		must(err)
		_, err = f.WriteString("lunch")
		must(err)
		must(f.Close())
	}
	must(os.Mkdir(dir, 0700))
	write(path)
	notified := make(chan uint64, 64)
	w, err := newWatcher(func(id uint64) { notified <- id })
	must(err)
	expect := func(step string, change func()) {
		t.Helper()
		w.arm(7, path)
		for len(notified) > 0 {
			<-notified
		}
		change()
		select {
		case id := <-notified:
			if id != 7 {
				t.Fatalf("%s: notified for %d", step, id)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: no notification", step)
		}
		time.Sleep(50 * time.Millisecond) // Let the rest of the burst arrive.
	}
	expect("write", func() { write(path) })
	expect("replace", func() {
		write(path + ".tmp")
		must(os.Rename(path+".tmp", path))
	})
	expect("write after replace", func() { write(path) })
	expect("delete", func() { must(os.Remove(path)) })
	expect("recreate", func() { write(path) })
	expect("delete directory", func() { must(os.RemoveAll(dir)) })
	expect("recreate directory", func() { must(os.Mkdir(dir, 0700)) })
	expect("recreate file", func() { write(path) })

	w.forget(7)
	for len(notified) > 0 {
		<-notified
	}
	write(path)
	select {
	case <-notified:
		t.Fatal("notified after forget")
	case <-time.After(200 * time.Millisecond):
	}
	if len(w.owners) != 0 || len(w.files) != 0 {
		t.Fatalf("descriptors retained: %v, %v", w.owners, w.files)
	}
}
