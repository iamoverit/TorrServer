package torr

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"

	"server/torr/storage/manualcache"
)

type testedCacheRequest struct {
	hash  metainfo.Hash
	index int
}

func waitForCacheRequest(t *testing.T, starts <-chan testedCacheRequest, hash metainfo.Hash, index int) {
	t.Helper()
	select {
	case request := <-starts:
		if request != (testedCacheRequest{hash, index}) {
			t.Fatalf("started %v, want %v", request, testedCacheRequest{hash, index})
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued download did not start")
	}
}

func TestManualCacheQueueRunsFIFOAndDeduplicates(t *testing.T) {
	first, second, third := metainfo.HashBytes([]byte("first")), metainfo.HashBytes([]byte("second")), metainfo.HashBytes([]byte("third"))
	starts := make(chan testedCacheRequest, 4)
	finish := make(chan error)
	service := &manualCacheService{
		run: func(ctx context.Context, hash metainfo.Hash, index int, progress func(int64, int64)) error {
			progress(2, 4)
			starts <- testedCacheRequest{hash, index}
			select {
			case err := <-finish:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	t.Cleanup(service.close)
	owner := &Torrent{}
	for _, job := range []struct {
		hash  metainfo.Hash
		index int
		owner *Torrent
	}{
		{first, 0, owner}, {second, 2, nil}, {first, 3, owner}, {third, 0, nil},
		{first, 0, owner}, {second, 2, nil}, {first, 3, owner},
	} {
		if err := service.enqueue(job.hash, job.index, job.owner); err != nil {
			t.Fatal(err)
		}
	}
	waitForCacheRequest(t, starts, first, 0)
	if owner.manualRequests.Load() != 2 {
		t.Fatal("duplicate or missing torrent pins")
	}
	status, _ := service.snapshot(first, 0, 0, 0)
	if !status.Running || status.RunningIndex == nil || *status.RunningIndex != 0 || status.Loaded != 2 ||
		!reflect.DeepEqual(status.Queued, map[int]int{3: 2}) {
		t.Fatalf("first torrent status = %+v", status)
	}
	status, _ = service.snapshot(second, 0, 0, 0)
	if status.Running || status.RunningIndex != nil || !reflect.DeepEqual(status.Queued, map[int]int{2: 1}) {
		t.Fatalf("second torrent status = %+v", status)
	}

	finish <- nil
	waitForCacheRequest(t, starts, second, 2)
	if owner.manualRequests.Load() != 1 {
		t.Fatal("the later same-owner job lost its pin")
	}
	finish <- errors.New("no peers")
	waitForCacheRequest(t, starts, first, 3)
	status, _ = service.snapshot(second, 0, 0, 0)
	if status == nil || status.Running || status.Error != "no peers" || status.RunningIndex != nil {
		t.Fatalf("finished failure was not retained: %+v", status)
	}
	if err := service.enqueue(second, 4, nil); err != nil {
		t.Fatal(err)
	}
	status, _ = service.snapshot(second, 0, 0, 0)
	if status == nil || status.Error != "" || status.Target != 0 || !reflect.DeepEqual(status.Queued, map[int]int{4: 2}) {
		t.Fatalf("queued retry retained the earlier failure: %+v", status)
	}
	finish <- nil
	waitForCacheRequest(t, starts, third, 0)
	if owner.manualRequests.Load() != 0 {
		t.Fatal("the finished owner's pin was not released")
	}
}

func TestManualCacheQueueClearAndDropPreserveOtherJobs(t *testing.T) {
	first, second, dropped, last := metainfo.HashBytes([]byte("first")), metainfo.HashBytes([]byte("second")),
		metainfo.HashBytes([]byte("dropped")), metainfo.HashBytes([]byte("last"))
	store, err := manualcache.Open(t.TempDir(), 16)
	if err != nil {
		t.Fatal(err)
	}
	starts := make(chan testedCacheRequest, 4)
	flushing := make(chan struct{})
	releaseFlush := make(chan struct{})
	service := &manualCacheService{
		store: store,
		run: func(ctx context.Context, hash metainfo.Hash, index int, _ func(int64, int64)) error {
			starts <- testedCacheRequest{hash, index}
			<-ctx.Done()
			return ctx.Err()
		},
		flushNotify: func() {
			close(flushing)
			<-releaseFlush
		},
	}
	t.Cleanup(service.close)
	defer close(releaseFlush)
	for _, job := range []testedCacheRequest{{first, 1}, {dropped, 0}, {first, 2}, {second, 0}} {
		if err := service.enqueue(job.hash, job.index, nil); err != nil {
			t.Fatal(err)
		}
	}
	waitForCacheRequest(t, starts, first, 1)
	if err := service.cancelTorrent(dropped, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	clearResult := make(chan error, 1)
	go func() { clearResult <- service.clear(first) }()
	select {
	case <-flushing:
	case <-time.After(3 * time.Second):
		t.Fatal("clear did not reach the completion flush")
	}
	if err := service.enqueue(last, 1, nil); err != nil {
		t.Fatal(err)
	}
	status, _ := service.snapshot(last, 0, 0, 0)
	if status == nil || !reflect.DeepEqual(status.Queued, map[int]int{1: 2}) {
		t.Fatalf("queue after clearing and dropping: %+v", status)
	}
	if status, _ := service.snapshot(first, 0, 0, 0); status != nil {
		t.Fatalf("clearing a torrent left requests queued: %+v", status)
	}
	select {
	case job := <-starts:
		t.Fatalf("job started while the cache clear was flushing: %v", job)
	default:
	}
	releaseFlush <- struct{}{}
	select {
	case err := <-clearResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("clear did not complete")
	}
	waitForCacheRequest(t, starts, second, 0)
}

func TestManualCacheQueueShutdownDiscardsPendingRequests(t *testing.T) {
	first, second := metainfo.HashBytes([]byte("first")), metainfo.HashBytes([]byte("second"))
	starts := make(chan testedCacheRequest, 2)
	canceled := make(chan struct{})
	release := make(chan struct{})
	service := &manualCacheService{
		run: func(ctx context.Context, hash metainfo.Hash, index int, _ func(int64, int64)) error {
			starts <- testedCacheRequest{hash, index}
			<-ctx.Done()
			close(canceled)
			<-release
			return ctx.Err()
		},
	}
	t.Cleanup(service.close)
	defer close(release)
	owner := &Torrent{}
	if err := service.enqueue(first, 0, owner); err != nil {
		t.Fatal(err)
	}
	if err := service.enqueue(second, 0, owner); err != nil {
		t.Fatal(err)
	}
	waitForCacheRequest(t, starts, first, 0)
	stopped := make(chan struct{})
	go func() {
		service.close()
		close(stopped)
	}()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not cancel the active request")
	}
	if err := service.enqueue(second, 1, owner); !errors.Is(err, ErrManualCacheUnavailable) {
		t.Fatalf("enqueue while shutdown waits returned %v", err)
	}
	if n := owner.manualRequests.Load(); n != 1 {
		t.Fatalf("shutdown should release pending pins immediately, got %d", n)
	}
	release <- struct{}{}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not finish")
	}
	if status, _ := service.snapshot(second, 0, 0, 0); status != nil || owner.manualRequests.Load() != 0 {
		t.Fatalf("shutdown retained a queue entry or owner pin: %+v, %d", status, owner.manualRequests.Load())
	}
	select {
	case job := <-starts:
		t.Fatalf("shutdown dispatched another job: %v", job)
	default:
	}
}
