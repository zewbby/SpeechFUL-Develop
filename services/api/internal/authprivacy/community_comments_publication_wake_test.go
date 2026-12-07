package authprivacy

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestCommentTextPublicationWakeRunsOutsideTheRound(t *testing.T) {
	config := DefaultWorkerConfig()
	config.Interval, config.MaxBackoff = time.Minute, time.Minute
	hints := commentPublicationHints{wake: make(chan struct{}, 1)}
	maintenance := make(chan struct{}, 2)
	woken := make(chan int, 2)
	w := &DurableWorker{
		config: config, commentWake: hints.wake,
		tasks: []durableTask{{"maintenance", func(ctx context.Context, _ int) (int, error) {
			maintenance <- struct{}{}
			<-ctx.Done()
			return 0, nil
		}}},
		commentTask: durableTask{"comments", func(ctx context.Context, limit int) (int, error) {
			woken <- limit
			return 1, nil
		}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("worker did not stop")
		}
	}()
	select {
	case <-maintenance:
	case <-time.After(3 * time.Second):
		t.Fatal("initial round did not start")
	}
	// Hold the hinted pass while both signals arrive so coalescing is observable.
	w.commentRun.Lock()
	hints.signal()
	hints.signal()
	if len(hints.wake) != 1 {
		w.commentRun.Unlock()
		t.Fatal("concurrent publication hints must coalesce")
	}
	w.commentRun.Unlock()
	select {
	case limit := <-woken:
		if limit != config.BatchSize {
			t.Fatalf("publication batch limit = %d", limit)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("committed comment waited for the maintenance round")
	}
	select {
	case <-maintenance:
		t.Fatal("comment hint started an unrelated sweep")
	default:
	}
}

func TestCommentTextPublicationWakePreservesPollingAndBackoff(t *testing.T) {
	for _, failed := range []bool{false, true} {
		hints := commentPublicationHints{wake: make(chan struct{}, 1)}
		var calls atomic.Int32
		w := &DurableWorker{config: DefaultWorkerConfig(), commentWake: hints.wake}
		w.commentTask = durableTask{"comments", func(context.Context, int) (int, error) {
			calls.Add(1)
			hints.signal()
			if failed {
				return 0, errors.New("publication unavailable")
			}
			time.Sleep(time.Millisecond)
			return 1, nil
		}}
		hints.signal()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		w.waitForNextRound(ctx, 100*time.Millisecond, true)
		err := ctx.Err()
		cancel()
		if err != nil || calls.Load() == 0 || failed && calls.Load() != 1 {
			t.Fatalf("polling deadline or failure backoff lost: failed=%t calls=%d err=%v", failed, calls.Load(), err)
		}
		previous := calls.Load()
		w.waitForNextRound(context.Background(), time.Millisecond, false)
		if calls.Load() != previous {
			t.Fatal("hint retried while the periodic worker was in backoff")
		}
	}
}

func TestCommentTextPublicationHintsWaitForConcurrentReceipts(t *testing.T) {
	p := commentPublicationHints{wake: make(chan struct{}, 1)}
	p.beginWrite()
	p.beginWrite()
	p.finishWrite(true)
	if len(p.wake) != 0 {
		t.Fatal("publisher competed with another in-flight receipt")
	}
	p.finishWrite(false)
	if len(p.wake) != 1 {
		t.Fatal("the last writer did not release the committed hint")
	}
	<-p.wake
	p.beginWrite()
	p.finishWrite(false)
	if len(p.wake) != 0 {
		t.Fatal("a replay or rollback woke the publisher")
	}

	p.beginWrite()
	p.beginWrite()
	p.beginWrite()
	p.finishWrite(true)
	p.firstReady = time.Now().Add(-time.Second)
	p.finishWrite(true)
	if len(p.wake) != 1 {
		t.Fatal("sustained submissions starved the publisher")
	}
	<-p.wake
	p.finishWrite(false)
	if len(p.wake) != 0 {
		t.Fatal("previously released hint was sent twice")
	}
}

func TestCommentTextPublicationHintsReleaseAFullBatch(t *testing.T) {
	hints := commentPublicationHints{wake: make(chan struct{}, 1)}
	for i := 0; i <= commentPublicationBatchSize; i++ {
		hints.beginWrite()
	}
	for i := 0; i < commentPublicationBatchSize-1; i++ {
		hints.finishWrite(true)
	}
	if len(hints.wake) != 0 {
		t.Fatal("sent an early partial batch while writes were still in flight")
	}
	hints.finishWrite(true)
	if len(hints.wake) != 1 {
		t.Fatal("a full batch waited for the remaining writer")
	}
	<-hints.wake
	hints.finishWrite(false)
	if len(hints.wake) != 0 {
		t.Fatal("the last writer replayed an already consumed hint")
	}
}

func TestCommentTextPublicationRoundPreservesMaintenanceProgress(t *testing.T) {
	hints := commentPublicationHints{wake: make(chan struct{}, 1)}
	var order []string
	task := func(name string) durableTask {
		return durableTask{name, func(context.Context, int) (int, error) {
			order = append(order, name)
			hints.signal()
			return 0, nil
		}}
	}
	worker := &DurableWorker{
		config: DefaultWorkerConfig(), commentTask: task("ready"), commentWake: hints.wake,
		tasks: []durableTask{task("first"), task("second"), task("comments"), task("last")},
	}
	if err := worker.runRound(context.Background(), hints.wake); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"first", "ready", "second", "comments", "ready", "last"}) {
		t.Fatalf("a ready batch must get one turn between maintenance tasks: %v", order)
	}
}
