// Package manualcache stores verified pieces downloaded by an explicit cache request.
package manualcache

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent/metainfo"
)

const directory = "pieces-v1"
const completeSuffix = ".piece"
const stagingSuffix = ".part"

var (
	ErrBusy     = errors.New("a manual cache download is already running")
	ErrCapacity = errors.New("requested pieces exceed manual cache capacity")
)

type pieceKey struct {
	hash  metainfo.Hash
	index int
}

func (k pieceKey) filename(suffix string) string {
	return k.hash.HexString() + "-" + strconv.Itoa(k.index) + suffix
}

func parsePieceFilename(name, suffix string) (key pieceKey, ok bool) {
	base, found := strings.CutSuffix(name, suffix)
	if !found || len(base) <= 2*metainfo.HashSize+1 || base[2*metainfo.HashSize] != '-' {
		return key, false
	}
	hash, index, _ := strings.Cut(base, "-")
	if key.hash.FromHexString(hash) != nil {
		return key, false
	}
	var err error
	key.index, err = strconv.Atoi(index)
	return key, err == nil && key.index >= 0 && key.filename(suffix) == name
}

type entry struct {
	length   int64
	accessed time.Time
}

type Store struct {
	mu       sync.Mutex
	root     *os.Root
	capacity int64
	entries  map[pieceKey]entry
	byHash   map[metainfo.Hash]int64
	used     int64
	reserved int64
	active   *Download
	closed   bool
}

// Open indexes completed pieces and removes staging files left by an interrupted download.
func Open(path string, capacity int64) (*Store, error) {
	if path == "" || capacity <= 0 {
		return nil, os.ErrInvalid
	}
	name := filepath.Join(path, directory)
	if err := os.MkdirAll(name, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, os.ErrInvalid
	}
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	s := &Store{
		root:     root,
		capacity: capacity,
		entries:  make(map[pieceKey]entry),
		byHash:   make(map[metainfo.Hash]int64),
	}
	if err := s.load(); err != nil {
		root.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	files, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		return err
	}
	for _, file := range files {
		if !file.Type().IsRegular() {
			continue
		}
		name := file.Name()
		if _, ok := parsePieceFilename(name, stagingSuffix); ok {
			if err := s.root.Remove(name); err != nil {
				return err
			}
			continue
		}
		key, ok := parsePieceFilename(name, completeSuffix)
		if !ok {
			continue
		}
		info, err := file.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		s.add(key, entry{info.Size(), info.ModTime()})
	}
	return s.makeSpace(0, nil, metainfo.Hash{})
}

// Begin records the pieces to keep while downloading. Incoming data claims disk space as it arrives.
func (s *Store) Begin(hash metainfo.Hash, pieces map[int]int64) (*Download, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	if s.active != nil {
		if !s.active.ending {
			return nil, ErrBusy
		}
		if err := s.active.endLocked(); err != nil {
			return nil, err
		}
	}
	if len(pieces) == 0 {
		return nil, os.ErrInvalid
	}
	selected := make(map[int]int64, len(pieces))
	var total int64
	for index, length := range pieces {
		if index < 0 || length <= 0 {
			return nil, os.ErrInvalid
		}
		if length > s.capacity-total {
			return nil, ErrCapacity
		}
		selected[index] = length
		total += length
	}
	d := &Download{
		store:    s,
		hash:     hash,
		selected: selected,
		staged:   make(map[int]int64),
		errors:   make(chan error, 1),
	}
	s.active = d
	return d, nil
}

func (s *Store) makeSpace(needed int64, kept map[int]int64, hash metainfo.Hash) error {
	if needed <= s.capacity-s.used-s.reserved {
		return nil
	}
	candidates := make([]pieceKey, 0, len(s.entries))
	for key, cached := range s.entries {
		if key.hash != hash || kept[key.index] != cached.length {
			candidates = append(candidates, key)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		return s.entries[candidates[i]].accessed.Before(s.entries[candidates[j]].accessed)
	})
	for _, key := range candidates {
		if err := s.remove(key); err != nil {
			return err
		}
		if needed <= s.capacity-s.used-s.reserved {
			return nil
		}
	}
	return ErrCapacity
}

func (s *Store) remove(key pieceKey) error {
	if err := s.removeFile(key.filename(completeSuffix)); err != nil {
		return err
	}
	s.forget(key)
	return nil
}

func (s *Store) removeFile(name string) error {
	info, err := s.root.Lstat(name)
	if err == nil && info.Mode().IsRegular() {
		err = s.root.Remove(name)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) add(key pieceKey, cached entry) {
	s.entries[key] = cached
	s.byHash[key.hash] += cached.length
	s.used += cached.length
}

func (s *Store) forget(key pieceKey) {
	length := s.entries[key].length
	s.used -= length
	s.byHash[key.hash] -= length
	if s.byHash[key.hash] == 0 {
		delete(s.byHash, key.hash)
	}
	delete(s.entries, key)
}

// ReadAt exposes only completed pieces to readers of the streaming cache.
func (s *Store) ReadAt(hash metainfo.Hash, index int, p []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, os.ErrClosed
	}
	return s.readComplete(pieceKey{hash, index}, p, off)
}

func (s *Store) readComplete(key pieceKey, p []byte, off int64) (int, error) {
	cached, ok := s.entries[key]
	if !ok {
		return 0, fs.ErrNotExist
	}
	file, err := s.root.Open(key.filename(completeSuffix))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			s.forget(key)
		}
		return 0, err
	}
	defer file.Close()
	cached.accessed = time.Now()
	s.entries[key] = cached
	return file.ReadAt(p, off)
}

func (s *Store) CachedBytes(hash metainfo.Hash) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byHash[hash]
}

// Clear removes the completed pieces of a torrent from the manual cache.
func (s *Store) Clear(hash metainfo.Hash) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return os.ErrClosed
	}
	if s.active != nil && s.active.hash == hash {
		if !s.active.ending {
			return ErrBusy
		}
		if err := s.active.endLocked(); err != nil {
			return err
		}
	}
	if s.byHash[hash] == 0 {
		return nil
	}
	var err error
	for key := range s.entries {
		if key.hash == hash {
			err = errors.Join(err, s.remove(key))
		}
	}
	return err
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	var err error
	if s.active != nil {
		err = s.active.endLocked()
	}
	s.closed = true
	return errors.Join(err, s.root.Close())
}
