package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSessionLock(t *testing.T) {
	var l sessionLock
	if !l.TryLock() {
		t.Fatal("TryLock failed on an unlocked lock")
	}
	if l.TryLock() {
		t.Fatal("TryLock succeeded on a locked lock")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := l.LockContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockContext on a locked lock: err = %v, want the context's", err)
	}
	// A waiter gets it when it is released.
	got := make(chan error, 1)
	go func() { got <- l.LockContext(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	l.Unlock()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	l.Unlock()
	l.Lock()
	l.Unlock()
	defer func() {
		if recover() == nil {
			t.Fatal("unlocking an unlocked lock did not panic")
		}
	}()
	l.Unlock()
}

// fakeChrome is a chromeHandle with no browser behind it.
type fakeChrome struct{ stopped atomic.Bool }

func (f *fakeChrome) Alive() bool          { return !f.stopped.Load() }
func (f *fakeChrome) stop(time.Duration)   { f.stopped.Store(true) }
func (f *fakeChrome) wsURL() string        { return "" }
func (f *fakeChrome) debugPort() int       { return 0 }
func (f *fakeChrome) downloadsDir() string { return "" }

// fakeRunning registers a session that counts as running.
func fakeRunning(t *testing.T, mgr *manager, id string, lastUsed time.Time) (*session, *fakeChrome) {
	t.Helper()
	s := bareSession(t, mgr, id, lastUsed)
	fc := &fakeChrome{}
	s.chrome = fc
	return s, fc
}

// makeRoom parks a session that is free rather than wait for one in the
// middle of an action, and when there is only a busy one it gives up,
// naming it, instead of waiting for as long as the action lasts.
func TestMakeRoom(t *testing.T) {
	now := time.Now()
	t.Run("parks a free session in preference to a busy one", func(t *testing.T) {
		mgr := bareManager(t)
		mgr.cfg.MaxRunning = 2
		busy, busyChrome := fakeRunning(t, mgr, "s-busy", now.Add(-time.Hour))
		_, freeChrome := fakeRunning(t, mgr, "s-free", now)
		busy.mu.Lock()
		defer busy.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		began := time.Now()
		if err := mgr.makeRoom(ctx, "s-new", ""); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > time.Second {
			t.Fatalf("makeRoom took %s with a free session to park", took)
		}
		if freeChrome.Alive() || !busyChrome.Alive() {
			t.Fatalf("free session running: %v, busy session running: %v; want the free one parked", freeChrome.Alive(), busyChrome.Alive())
		}
	})
	t.Run("gives up on a session that stays busy", func(t *testing.T) {
		mgr := bareManager(t)
		mgr.cfg.MaxRunning = 1
		busy, busyChrome := fakeRunning(t, mgr, "s-busy", now)
		busy.mu.Lock()

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		began := time.Now()
		err := mgr.makeRoom(ctx, "s-new", "")
		if err == nil || !strings.Contains(err.Error(), "s-busy") || !strings.Contains(err.Error(), "no room for another Chrome") {
			t.Fatalf("makeRoom with the only session busy: err = %v, want it to name the session", err)
		}
		if took := time.Since(began); took > 2*time.Second {
			t.Fatalf("makeRoom took %s to give up", took)
		}
		if !busyChrome.Alive() {
			t.Fatal("the busy session was parked under its own action")
		}

		// Once the action ends, the session is parked as before.
		busy.mu.Unlock()
		if err := mgr.makeRoom(context.Background(), "s-new", ""); err != nil {
			t.Fatal(err)
		}
		if busyChrome.Alive() {
			t.Fatal("the session was not parked once it was free")
		}
	})
	t.Run("waits for a busy session that frees up", func(t *testing.T) {
		mgr := bareManager(t)
		mgr.cfg.MaxRunning = 1
		busy, busyChrome := fakeRunning(t, mgr, "s-busy", now)
		busy.mu.Lock()
		time.AfterFunc(150*time.Millisecond, busy.mu.Unlock)
		if err := mgr.makeRoom(context.Background(), "s-new", ""); err != nil {
			t.Fatal(err)
		}
		if busyChrome.Alive() {
			t.Fatal("the session was not parked")
		}
	})
	t.Run("leaves room alone when there is some", func(t *testing.T) {
		mgr := bareManager(t)
		mgr.cfg.MaxRunning = 2
		_, c := fakeRunning(t, mgr, "s-one", now)
		if err := mgr.makeRoom(context.Background(), "s-new", ""); err != nil {
			t.Fatal(err)
		}
		if !c.Alive() {
			t.Fatal("a session was parked with room to spare")
		}
	})
}

// A new session that cannot be given room is not left behind.
func TestStartFailsWithoutRoom(t *testing.T) {
	mgr := bareManager(t)
	mgr.cfg.MaxRunning = 1
	busy, _ := fakeRunning(t, mgr, "s-busy", time.Now())
	busy.mu.Lock()
	defer busy.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := mgr.start(ctx, startOptions{Device: nativeDevice})
	if err == nil || !strings.Contains(err.Error(), "s-busy") {
		t.Fatalf("start with no room: err = %v, want it to name the busy session", err)
	}
	if got := len(mgr.list()); got != 1 {
		t.Fatalf("%d sessions after a failed start, want the 1 there was", got)
	}
	entries, err := os.ReadDir(mgr.cfg.SessionsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "s-busy" {
		t.Fatalf("session directories after a failed start: %v, want only s-busy", entries)
	}
}

// One pass of the reaper parks what is idle and deletes what is old, and
// waits for no session to do it: a busy one is left for a later pass.
func TestReapWaitsForNoSession(t *testing.T) {
	mgr := bareManager(t)
	mgr.cfg.IdlePark, mgr.cfg.MaxAge = time.Minute, time.Hour
	now := time.Now()
	idleAgo, oldAgo := now.Add(-2*time.Minute), now.Add(-2*time.Hour)

	fresh, freshChrome := fakeRunning(t, mgr, "s-fresh", now)
	_, idleChrome := fakeRunning(t, mgr, "s-idle", idleAgo)
	idleBusy, idleBusyChrome := fakeRunning(t, mgr, "s-idle-busy", idleAgo)
	watched, watchedChrome := fakeRunning(t, mgr, "s-watched", idleAgo)
	old := bareSession(t, mgr, "s-old", oldAgo)
	oldBusy := bareSession(t, mgr, "s-old-busy", oldAgo)
	watched.viewers.Store(1)
	idleBusy.mu.Lock()
	defer idleBusy.mu.Unlock()
	oldBusy.mu.Lock()
	defer oldBusy.mu.Unlock()

	done := make(chan struct{})
	go func() { mgr.reap(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the reaper is waiting on a busy session")
	}

	if !freshChrome.Alive() {
		t.Error("a session in recent use was parked")
	}
	if idleChrome.Alive() {
		t.Error("the idle session was not parked")
	}
	if !idleBusyChrome.Alive() {
		t.Error("an idle-looking session in the middle of an action was parked")
	}
	if !watchedChrome.Alive() {
		t.Error("a session with a live view open was parked")
	}
	if _, err := mgr.get(old.meta.ID); err == nil {
		t.Error("the old session was not deleted")
	}
	if _, err := os.Stat(old.dir); !os.IsNotExist(err) {
		t.Errorf("the old session's directory is still there (%v)", err)
	}
	if _, err := mgr.get(oldBusy.meta.ID); err != nil {
		t.Error("an old-looking session in the middle of an action was deleted")
	}
	if _, err := mgr.get(fresh.meta.ID); err != nil {
		t.Error("a session in recent use was deleted")
	}
}
