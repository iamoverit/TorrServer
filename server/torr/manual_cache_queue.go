package torr

import (
	"context"
	"errors"
	"slices"

	"github.com/anacrolix/torrent/metainfo"

	"server/log"
	cacheState "server/torr/storage/state"
)

const (
	maxPendingManualCacheJobs = 1024
	maxManualCacheResults     = 256
)

type manualCacheRunner func(context.Context, metainfo.Hash, int, func(int64, int64)) error

func (m *manualCacheService) enqueue(hash metainfo.Hash, index int, owner *Torrent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.run == nil {
		return ErrManualCacheUnavailable
	}
	if m.blocked != nil && *m.blocked == hash {
		return ErrManualCacheBusy
	}
	if m.job != nil && m.job.hash == hash && m.job.index == index {
		return nil
	}
	for _, job := range m.pending {
		if job.hash == hash && job.index == index {
			return nil
		}
	}
	if len(m.pending) == maxPendingManualCacheJobs {
		return ErrManualCacheQueueFull
	}
	if owner != nil {
		owner.manualRequests.Add(1)
	}
	m.forgetLocked(hash)
	m.pending = append(m.pending, &manualCacheJob{hash: hash, index: index, owner: owner})
	m.dispatchLocked()
	return nil
}

func (m *manualCacheService) dispatchLocked() {
	if m.run == nil || m.job != nil || m.blocked != nil || len(m.pending) == 0 {
		return
	}
	job := m.pending[0]
	m.pending[0] = nil
	m.pending = m.pending[1:]

	ctx, cancel := context.WithCancel(context.Background())
	job.cancel = cancel
	job.done = make(chan struct{})
	job.status.Running = true
	job.status.RunningIndex = &job.index
	m.job = job
	run := m.run
	go m.execute(ctx, job, run)
}

func (m *manualCacheService) execute(ctx context.Context, job *manualCacheJob, run manualCacheRunner) {
	defer job.cancel()
	err := run(ctx, job.hash, job.index, func(loaded, target int64) {
		m.mu.Lock()
		job.status.Loaded, job.status.Target = loaded, target
		m.mu.Unlock()
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		log.TLogln("manual cache:", job.hash, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	releaseManualCacheOwner(job)
	if m.job == job {
		m.job = nil
		if ctx.Err() == nil {
			job.status.Running = false
			job.status.RunningIndex = nil
			if err != nil {
				job.status.Error = err.Error()
			}
			m.rememberLocked(job.hash, job.status)
		}
	}
	close(job.done)
	m.dispatchLocked()
}

func releaseManualCacheOwner(job *manualCacheJob) {
	if job.owner != nil {
		job.owner.manualRequests.Add(-1)
		job.owner = nil
	}
}

func (m *manualCacheService) rememberLocked(hash metainfo.Hash, status cacheState.ManualCacheStatus) {
	if m.results == nil {
		m.results = make(map[metainfo.Hash]cacheState.ManualCacheStatus)
	}
	m.forgetLocked(hash)
	m.results[hash] = status
	m.resultOrder = append(m.resultOrder, hash)
	if len(m.resultOrder) > maxManualCacheResults {
		delete(m.results, m.resultOrder[0])
		m.resultOrder = m.resultOrder[1:]
	}
}

func (m *manualCacheService) forgetLocked(hash metainfo.Hash) {
	if _, exists := m.results[hash]; exists {
		delete(m.results, hash)
		m.resultOrder = slices.DeleteFunc(m.resultOrder, func(value metainfo.Hash) bool { return value == hash })
	}
}

// cancelTorrent removes one torrent's requests and waits for its active job
// to release the store. Other torrents can still enqueue during the operation.
func (m *manualCacheService) cancelTorrent(hash metainfo.Hash, operation func() error) error {
	m.operations.Lock()
	defer m.operations.Unlock()

	m.mu.Lock()
	m.blocked = &hash
	m.pending = slices.DeleteFunc(m.pending, func(job *manualCacheJob) bool {
		if job.hash != hash {
			return false
		}
		releaseManualCacheOwner(job)
		return true
	})
	m.forgetLocked(hash)
	var done <-chan struct{}
	if m.job != nil && m.job.hash == hash {
		m.job.cancel()
		done = m.job.done
	}
	m.mu.Unlock()
	if done != nil {
		<-done
	}

	defer func() {
		m.mu.Lock()
		m.blocked = nil
		m.dispatchLocked()
		m.mu.Unlock()
	}()
	return operation()
}
