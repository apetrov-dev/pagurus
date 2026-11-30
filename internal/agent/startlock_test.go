package agent

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// At most startSlots hold at once; a waiter gives up when its context ends.
func TestHostStartLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "start.lock")
	var in, maxIn atomic.Int32
	done := make(chan struct{})
	for i := 0; i < startSlots+2; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			release, _, err := hostStartLock(context.Background(), path, 0)
			if err != nil {
				t.Error(err)
				return
			}
			n := in.Add(1)
			for m := maxIn.Load(); n > m && !maxIn.CompareAndSwap(m, n); m = maxIn.Load() {
			}
			time.Sleep(150 * time.Millisecond)
			in.Add(-1)
			release()
		}()
	}
	for i := 0; i < startSlots+2; i++ {
		<-done
	}
	if maxIn.Load() != startSlots {
		t.Fatalf("%d holders at once, want %d", maxIn.Load(), startSlots)
	}

	defer holdSlots(t, path, startSlots)[0]()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, waited, err := hostStartLock(ctx, path, 0); err == nil || waited < 250*time.Millisecond {
		t.Fatalf("taker with no free slot: err %v after %s, want a context error after ~300ms", err, waited)
	}
	if r, _, err := hostStartLock(context.Background(), "", 0); err != nil {
		t.Fatal(err)
	} else {
		r()
	}
}

// A priority service that starts waiting after an ordinary one still gets the
// lock first when the holder releases (mqtt-ha behind five services, 2026-10-20).
func TestStartLockPriorityGoesFirst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "start.lock")
	hold := holdSlots(t, path, startSlots)[0]
	order := make(chan string, 2)
	take := func(name string, prio int) {
		release, _, err := hostStartLock(context.Background(), path, prio)
		if err != nil {
			t.Error(err)
			return
		}
		order <- name
		time.Sleep(50 * time.Millisecond)
		release()
	}
	go take("ordinary", 0)
	time.Sleep(300 * time.Millisecond) // the ordinary one is already waiting
	go take("priority", 1)
	time.Sleep(300 * time.Millisecond)
	hold()
	if first := <-order; first != "priority" {
		t.Fatalf("%s got the lock first, want priority", first)
	}
	if second := <-order; second != "ordinary" {
		t.Fatalf("then %s, want ordinary", second)
	}
}

// Higher levels go first, whatever order they start waiting in.
func TestStartLockLevelsGoHighestFirst(t *testing.T) {
	path := filepath.Join(t.TempDir(), "start.lock")
	hold := holdSlots(t, path, startSlots)[0]
	order := make(chan int, 4)
	for _, l := range []int{0, 1, 3, 2} { // lowest waits first
		go func() {
			release, _, err := hostStartLock(context.Background(), path, l)
			if err != nil {
				t.Error(err)
				return
			}
			order <- l
			time.Sleep(50 * time.Millisecond)
			release()
		}()
		time.Sleep(150 * time.Millisecond)
	}
	hold()
	for _, want := range []int{3, 2, 1, 0} {
		if got := <-order; got != want {
			t.Fatalf("level %d got the lock, want %d", got, want)
		}
	}
}

// A higher level that has its slot no longer keeps lower ones out of the rest.
func TestStartLockPriorityLeavesOtherSlot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "start.lock")
	high, _, err := hostStartLock(context.Background(), path, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer high()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	low, _, err := hostStartLock(ctx, path, 0)
	if err != nil {
		t.Fatalf("level 0 beside a starting level 3: %v", err)
	}
	low()
}

// holdSlots takes n slots at level 0 and returns their release funcs.
func holdSlots(t *testing.T, path string, n int) []func() {
	t.Helper()
	var held []func()
	for range n {
		release, _, err := hostStartLock(context.Background(), path, 0)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, release)
	}
	return held
}
