package torr

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"server/torr/storage/manualcache"
)

func TestDownloadToManualCacheFromLocalPeer(t *testing.T) {
	const pieceLength = 16 << 10
	const capacity = 4 * pieceLength
	data := make([]byte, 5*pieceLength)
	for i := range data {
		data[i] = byte(i/pieceLength + 1)
	}
	// The files are stored in lexical order, but the web list shows Episode 2 first.
	info := metainfo.Info{
		Name: "Show", PieceLength: pieceLength,
		Files: []metainfo.FileInfo{
			{Path: []string{"Episode 10.bin"}, Length: 2 * pieceLength},
			{Path: []string{"Episode 2.bin"}, Length: 3 * pieceLength},
		},
	}
	var err error
	info.Pieces, err = metainfo.GeneratePieces(bytes.NewReader(data), pieceLength, nil)
	if err != nil {
		t.Fatal(err)
	}
	metadata := metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info)}

	config := torrent.NewDefaultClientConfig().SetListenAddr("127.0.0.1:0")
	config.NoDHT = true
	config.DisablePEX = true
	config.DisableUTP = true
	config.DisableIPv6 = true
	config.NoDefaultPortForwarding = true
	seedConfig := *config
	seedConfig.DefaultStorage = manualCacheSeed(data)
	seedConfig.Seed = true
	seedConfig.DisableAcceptRateLimiting = true
	seed, err := torrent.NewClient(&seedConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Close()
	seeded, err := seed.AddTorrent(&metadata)
	if err != nil {
		t.Fatal(err)
	}

	peer := []byte{127, 0, 0, 1, 0, 0}
	binary.BigEndian.PutUint16(peer[4:], uint16(seed.LocalPort()))
	response := bencode.MustMarshal(map[string]any{"interval": 60, "peers": string(peer)})
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(response)
	}))
	defer tracker.Close()
	spec := *torrent.TorrentSpecFromMetaInfo(&metadata)
	spec.Trackers = [][]string{{tracker.URL}}
	store, err := manualcache.Open(t.TempDir(), capacity)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for _, job := range []struct {
		name         string
		fileIndex    int
		magnet       bool
		cachedPieces []int
		sentPieces   int64
	}{
		{"one file", 2, false, []int{0, 1}, 2},
		{"ordered prefix from magnet with eviction", 0, true, []int{0, 2, 3, 4}, 3},
	} {
		t.Run(job.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			before := seeded.Stats()
			var loaded, target int64
			jobSpec := spec
			if job.magnet {
				jobSpec.InfoBytes = nil
			}
			err := downloadToManualCache(ctx, *config, jobSpec, store, job.fileIndex, capacity, 8*time.Second,
				func(downloaded, planned int64) { loaded, target = downloaded, planned })
			if err != nil {
				t.Fatal(err)
			}
			after := seeded.Stats()
			if sent, want := after.BytesWrittenData.Int64()-before.BytesWrittenData.Int64(), job.sentPieces*pieceLength; sent != want {
				t.Fatalf("seed uploaded %d bytes, want %d", sent, want)
			}
			want := int64(len(job.cachedPieces) * pieceLength)
			if cached := store.CachedBytes(spec.InfoHash); cached != want || loaded != want || target != want {
				t.Fatalf("cached=%d loaded=%d target=%d, want %d", cached, loaded, target, want)
			}
			got := make([]byte, pieceLength)
			for i := range info.NumPieces() {
				n, err := store.ReadAt(spec.InfoHash, i, got, 0)
				if !slices.Contains(job.cachedPieces, i) {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("piece %d should be absent, read %d bytes with error %v", i, n, err)
					}
					continue
				}
				if err != nil || n != pieceLength || !bytes.Equal(got, data[i*pieceLength:(i+1)*pieceLength]) {
					t.Errorf("piece %d does not match the seed, read %d bytes with error %v", i, n, err)
				}
			}
		})
	}
}

type manualCacheSeed []byte

func (s manualCacheSeed) OpenTorrent(*metainfo.Info, metainfo.Hash) (storage.TorrentImpl, error) {
	return s, nil
}

func (s manualCacheSeed) Piece(p metainfo.Piece) storage.PieceImpl {
	start := p.Offset()
	return manualCacheSeedPiece{bytes.NewReader(s[start : start+p.Length()])}
}

func (manualCacheSeed) Close() error { return nil }

type manualCacheSeedPiece struct{ *bytes.Reader }

func (manualCacheSeedPiece) WriteAt([]byte, int64) (int, error) { return 0, os.ErrPermission }
func (manualCacheSeedPiece) MarkComplete() error                { return nil }
func (manualCacheSeedPiece) MarkNotComplete() error             { return nil }
func (manualCacheSeedPiece) Completion() storage.Completion {
	return storage.Completion{Complete: true, Ok: true}
}
