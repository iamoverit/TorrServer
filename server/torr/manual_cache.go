package torr

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"server/log"
	"server/settings"
	"server/torr/storage/manualcache"
	cacheState "server/torr/storage/state"
)

var (
	ErrManualCacheTorrentNotFound = errors.New("torrent not found")
	ErrManualCacheBusy            = errors.New("another manual cache download is running")
	ErrManualCacheUnavailable     = errors.New("manual cache is unavailable")
)

type manualCacheService struct {
	mu          sync.Mutex
	directory   string
	capacity    int64
	idleTimeout time.Duration
	store       *manualcache.Store
	job         *manualCacheJob
	clearing    bool
}

type manualCacheJob struct {
	hash   metainfo.Hash
	index  int
	cancel context.CancelFunc
	done   chan struct{}
	status cacheState.ManualCacheStatus
}

func (m *manualCacheService) configure(sets *settings.BTSets) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.directory = sets.ManualCacheDirectory()
	m.capacity = sets.ManualCacheSize
	if m.capacity <= 0 {
		m.capacity = settings.DefaultManualCacheSize
	}
	m.idleTimeout = time.Minute + time.Duration(max(0, sets.TorrentDisconnectTimeout))*time.Second
}

func (m *manualCacheService) close() {
	m.mu.Lock()
	store, job := m.store, m.job
	m.directory, m.store, m.job = "", nil, nil
	m.mu.Unlock()
	if job != nil {
		job.cancel()
		<-job.done
	}
	if store != nil {
		if err := store.Close(); err != nil {
			log.TLogln("close manual cache:", err)
		}
	}
}

// openStore must be called under m.mu. Reads can reopen an existing on-disk
// cache after a restart, while a fresh installation creates it on demand.
func (m *manualCacheService) openStore(create bool) (*manualcache.Store, error) {
	if m.store != nil || m.directory == "" {
		return m.store, nil
	}
	if !create {
		if _, err := os.Stat(m.directory); err != nil {
			return nil, err
		}
	}
	store, err := manualcache.Open(m.directory, m.capacity)
	if err != nil {
		return nil, err
	}
	m.store = store
	return store, nil
}

func (m *manualCacheService) streamStore(hash metainfo.Hash) *manualcache.Store {
	m.mu.Lock()
	defer m.mu.Unlock()
	store, _ := m.openStore(false)
	downloading := m.job != nil && m.job.hash == hash && m.job.status.Running
	if store != nil && (downloading || store.CachedBytes(hash) > 0) {
		return store
	}
	return nil
}

func (m *manualCacheService) status(hash metainfo.Hash) *cacheState.ManualCacheStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	var status cacheState.ManualCacheStatus
	store, _ := m.openStore(false)
	if m.job != nil && m.job.hash == hash {
		status = m.job.status
	}
	if store != nil {
		status.Cached = store.CachedBytes(hash)
	}
	if status == (cacheState.ManualCacheStatus{}) {
		return nil
	}
	return &status
}

func ManualCacheStatus(hashHex string) *cacheState.ManualCacheStatus {
	hash, ok := hashFromHex(hashHex)
	if !ok || bts == nil {
		return nil
	}
	return bts.manual.status(hash)
}

// ClearManualCache removes this torrent's verified manual pieces and stops a
// download for the same torrent before clearing its storage.
func ClearManualCache(hashHex string) error {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return ErrManualCacheTorrentNotFound
	}
	bt := bts
	if bt == nil {
		return ErrManualCacheUnavailable
	}
	bt.mu.RLock()
	defer bt.mu.RUnlock()
	if bt.client == nil {
		return ErrManualCacheUnavailable
	}
	return bt.manual.clear(hash)
}

func (m *manualCacheService) clear(hash metainfo.Hash) error {
	m.mu.Lock()
	if m.clearing {
		m.mu.Unlock()
		return ErrManualCacheBusy
	}
	if job := m.job; job != nil && job.hash == hash && job.status.Running {
		// The worker takes m.mu before closing done. Block new manual jobs
		// while releasing the mutex so the canceled worker can finish.
		m.clearing = true
		job.cancel()
		m.mu.Unlock()
		<-job.done
		m.mu.Lock()
		m.clearing = false
	}
	defer m.mu.Unlock()

	store, err := m.openStore(false)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if store != nil {
		if err := store.Clear(hash); err != nil {
			return err
		}
	}
	if m.job != nil && m.job.hash == hash {
		m.job = nil
	}
	return nil
}

// StartManualCache copies the torrent specification and configures an isolated
// BitTorrent client. The streaming client is used only to look up metadata.
func StartManualCache(hashHex string, index int) error {
	hash, ok := hashFromHex(hashHex)
	if !ok {
		return ErrManualCacheTorrentNotFound
	}
	bt := bts
	if bt == nil {
		return ErrManualCacheUnavailable
	}
	tor := bt.GetTorrent(hash)
	if tor == nil {
		tor = GetTorrentDB(hash)
	}
	if tor == nil || tor.TorrentSpec == nil {
		return ErrManualCacheTorrentNotFound
	}
	tor.muTorrent.Lock()
	spec := *tor.TorrentSpec
	if tor.Torrent != nil && tor.Torrent.Info() != nil {
		spec.InfoBytes = tor.Torrent.Metainfo().InfoBytes
	}
	tor.muTorrent.Unlock()

	bt.mu.RLock()
	defer bt.mu.RUnlock()
	if bt.client == nil {
		return ErrManualCacheUnavailable
	}
	return bt.manual.start(*bt.config, spec, index)
}

func (m *manualCacheService) start(config torrent.ClientConfig, spec torrent.TorrentSpec, index int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.clearing {
		return ErrManualCacheBusy
	}
	if m.job != nil && m.job.status.Running {
		if m.job.hash == spec.InfoHash && m.job.index == index {
			return nil
		}
		return ErrManualCacheBusy
	}
	store, err := m.openStore(true)
	if err != nil {
		return fmt.Errorf("open manual cache: %w", err)
	}
	if store == nil {
		return ErrManualCacheUnavailable
	}

	ctx, cancel := context.WithCancel(context.Background())
	job := &manualCacheJob{
		hash: spec.InfoHash, index: index, cancel: cancel, done: make(chan struct{}),
		status: cacheState.ManualCacheStatus{Running: true},
	}
	m.job = job
	capacity, idleTimeout := m.capacity, m.idleTimeout
	go func() {
		defer close(job.done)
		defer cancel()
		err := downloadToManualCache(ctx, config, spec, store, index, capacity, idleTimeout, func(loaded, target int64) {
			m.mu.Lock()
			job.status.Loaded, job.status.Target = loaded, target
			m.mu.Unlock()
		})
		m.mu.Lock()
		job.status.Running = false
		if err != nil && !errors.Is(err, context.Canceled) {
			job.status.Error = err.Error()
			log.TLogln("manual cache:", job.hash, err)
		}
		m.mu.Unlock()
	}()
	return nil
}

// The storage is opened by the torrent client once metadata is available. That
// lets magnets resolve metadata using the isolated client as well.
type manualDownloadStorage struct {
	store     *manualcache.Store
	index     int
	capacity  int64
	openError chan error
	plan      manualCachePlan
	download  *manualcache.Download
}

func (s *manualDownloadStorage) OpenTorrent(info *metainfo.Info, hash metainfo.Hash) (_ storage.TorrentImpl, err error) {
	defer func() {
		if err != nil {
			select {
			case s.openError <- err:
			default:
			}
		}
	}()
	s.plan, err = planManualCache(info, s.index, s.capacity)
	if err != nil {
		return nil, err
	}
	s.download, err = s.store.Begin(hash, s.plan.lengths)
	if err != nil {
		return nil, err
	}
	return s.download.OpenTorrent(info, hash)
}

func (s *manualDownloadStorage) Close() error {
	if s.download != nil {
		return s.download.End()
	}
	return nil
}

func downloadToManualCache(ctx context.Context, config torrent.ClientConfig, spec torrent.TorrentSpec, store *manualcache.Store,
	index int, capacity int64, idleTimeout time.Duration, progress func(loaded, target int64)) (err error) {
	backend := &manualDownloadStorage{store: store, index: index, capacity: capacity, openError: make(chan error, 1)}
	defer func() { err = errors.Join(err, backend.Close()) }()
	config.ListenPort = 0
	config.PeerID = ""
	config.NoDefaultPortForwarding = true
	config.NoUpload = true
	config.Seed = false
	config.DefaultStorage = backend
	spec.Storage = backend
	client, err := torrent.NewClient(&config)
	if err != nil {
		return err
	}
	defer func() {
		client.Close()
		for _, server := range client.DhtServers() {
			if dht, ok := server.(torrent.AnacrolixDhtServerWrapper); ok {
				dht.Close()
			}
		}
	}()
	tor, _, err := client.AddTorrentSpec(&spec)
	if err != nil {
		return err
	}
	metadataTimeout := time.NewTimer(idleTimeout)
	defer metadataTimeout.Stop()
	select {
	case <-tor.GotInfo():
		metadataTimeout.Stop()
	case err := <-backend.openError:
		return err
	case <-metadataTimeout.C:
		return errors.New("timed out waiting for torrent metadata")
	case <-ctx.Done():
		return ctx.Err()
	}
	return cacheManualPieces(ctx, tor, backend.plan, idleTimeout, progress, backend.download.Errors())
}

func cacheManualPieces(ctx context.Context, tor *torrent.Torrent, plan manualCachePlan, idleTimeout time.Duration,
	progress func(loaded, target int64), storageErrors <-chan error) error {
	changes := tor.SubscribePieceStateChanges()
	defer changes.Close()
	ticker := time.NewTicker(min(5*time.Second, idleTimeout))
	defer ticker.Stop()
	closed := tor.Closed()
	lastProgress := time.Now()
	stats := tor.Stats()
	lastRead := stats.BytesReadUsefulData.Int64()
	var loaded int64
	progress(0, plan.size)
	for _, index := range plan.order {
		if err := ctx.Err(); err != nil {
			return err
		}
		piece := tor.Piece(index)
		piece.SetPriority(torrent.PiecePriorityNow)
		for !tor.PieceState(index).Complete {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-closed:
				return errors.New("torrent closed during manual cache download")
			case err := <-storageErrors:
				return err
			case _, ok := <-changes.Values:
				if !ok {
					return errors.New("torrent closed during manual cache download")
				}
			case now := <-ticker.C:
				stats := tor.Stats()
				read := stats.BytesReadUsefulData.Int64()
				if read != lastRead {
					lastProgress, lastRead = now, read
				} else if now.Sub(lastProgress) >= idleTimeout {
					return errors.New("manual cache download stalled waiting for torrent data")
				}
			}
		}
		piece.SetPriority(torrent.PiecePriorityNone)
		lastProgress = time.Now()
		loaded += plan.lengths[index]
		progress(loaded, plan.size)
	}
	return nil
}
