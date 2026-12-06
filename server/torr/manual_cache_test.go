package torr

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"

	"server/torr/storage/manualcache"
)

func TestManualCachePlanUsesFileIDsAndFitsWholePieces(t *testing.T) {
	info := &metainfo.Info{
		Name: "Show", PieceLength: 4, Pieces: make([]byte, 7*metainfo.HashSize),
		Files: []metainfo.FileInfo{
			{Path: []string{"Episode 1.mkv"}, Length: 4},
			{Path: []string{"Episode 10.mkv"}, Length: 12},
			{Path: []string{"Episode 2.mkv"}, Length: 11},
		},
	}
	for _, tc := range []struct {
		name     string
		index    int
		capacity int64
		order    []int
		size     int64
	}{
		{"whole torrent including short last piece", 0, 27, []int{0, 4, 5, 6, 1, 2, 3}, 27},
		{"start of the next numbered file", 0, 10, []int{0, 4}, 8},
		{"only the selected file", 2, 11, []int{4, 5, 6}, 11},
		{"start of an oversized selected file", 2, 5, []int{4}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planManualCache(info, tc.index, tc.capacity)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(plan.order, tc.order) || plan.size != tc.size {
				t.Fatalf("plan = %v, %d bytes; want %v, %d bytes", plan.order, plan.size, tc.order, tc.size)
			}
		})
	}
	if _, err := planManualCache(info, 4, 27); err == nil {
		t.Fatal("out-of-range file ID was accepted")
	}
	if _, err := planManualCache(info, 0, 3); err == nil {
		t.Fatal("cache smaller than the first piece was accepted")
	}
}

func TestManualCachePlanCountsSharedPieceOnce(t *testing.T) {
	info := &metainfo.Info{
		Name: "Torrent", PieceLength: 4, Pieces: make([]byte, 3*metainfo.HashSize),
		Files: []metainfo.FileInfo{
			{Path: []string{"a"}, Length: 6},
			{Path: []string{"b"}, Length: 3},
		},
	}
	plan, err := planManualCache(info, 0, 9)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plan.order, []int{0, 1, 2}) || plan.size != 9 {
		t.Fatalf("plan = %v, %d bytes; shared piece must be counted once", plan.order, plan.size)
	}
}

func TestManualCacheClearCancelsDownloadBeforeDeletingPieces(t *testing.T) {
	store, err := manualcache.Open(t.TempDir(), 8)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hash := metainfo.HashBytes([]byte(t.Name()))
	download, err := store.Begin(hash, map[int]int64{0: 4, 1: 4})
	if err != nil {
		t.Fatal(err)
	}
	info := &metainfo.Info{Name: "media", PieceLength: 4, Length: 8, Pieces: make([]byte, 2*metainfo.HashSize)}
	piece := download.Piece(info.Piece(0))
	if _, err := piece.WriteAt([]byte("data"), 0); err != nil {
		t.Fatal(err)
	}
	if err := piece.MarkComplete(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	job := &manualCacheJob{hash: hash, cancel: cancel, done: make(chan struct{})}
	job.status.Running = true
	service := &manualCacheService{store: store, job: job}
	workerResult := make(chan error, 1)
	go func() {
		defer close(job.done)
		<-ctx.Done()
		workerResult <- download.End()
		service.mu.Lock()
		job.status.Running = false
		service.mu.Unlock()
	}()
	clearResult := make(chan error, 1)
	go func() { clearResult <- service.clear(hash) }()
	select {
	case err := <-clearResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("clearing the manual cache did not stop the active download")
	}
	if err := <-workerResult; err != nil {
		t.Fatal(err)
	}
	if got := store.CachedBytes(hash); got != 0 {
		t.Fatalf("still have %d bytes after clearing the manual cache", got)
	}
	if status := service.status(hash); status != nil {
		t.Fatalf("cleared torrent still has manual cache status: %+v", status)
	}
}

func TestHTTPRangePrefersManualCacheAndFallsBackAcrossPieces(t *testing.T) {
	store, err := manualcache.Open(t.TempDir(), 8)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	info := &metainfo.Info{Name: "media", PieceLength: 4, Length: 12, Pieces: make([]byte, 3*metainfo.HashSize)}
	hash := metainfo.HashBytes([]byte(t.Name()))
	download, err := store.Begin(hash, map[int]int64{0: 4, 2: 4})
	if err != nil {
		t.Fatal(err)
	}
	for index, data := range map[int]string{0: "ABCD", 2: "IJKL"} {
		piece := download.Piece(info.Piece(index))
		if _, err := piece.WriteAt([]byte(data), 0); err != nil {
			t.Fatal(err)
		}
		if err := piece.MarkComplete(); err != nil {
			t.Fatal(err)
		}
	}
	if err := download.End(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		requestRange, expected string
		fallbackOpens          int
	}{
		{"bytes=1-8", "DefghIJK", 1},
		{"bytes=6-9", "IJKL", 0},
	} {
		t.Run(tc.requestRange, func(t *testing.T) {
			assertManualCacheRange(t, store, hash, tc.requestRange, tc.expected, tc.fallbackOpens)
		})
	}
}

func assertManualCacheRange(t *testing.T, store *manualcache.Store, hash metainfo.Hash, requestRange, expected string, fallbackOpens int) {
	t.Helper()
	opens := 0
	reader := &manualCacheReader{
		store: store, hash: hash, pieceLength: 4, fileOffset: 2, length: 10,
		open: func() (io.ReadSeekCloser, error) {
			opens++
			return &streamReader{ReadSeeker: strings.NewReader("cdefghijkl"), close: func() {}}, nil
		},
	}
	defer reader.Close()
	request := httptest.NewRequest(http.MethodGet, "/stream/clip.mp4", nil)
	request.Header.Set("Range", requestRange)
	response := httptest.NewRecorder()
	http.ServeContent(response, request, "clip.mp4", time.Time{}, newBufferedStreamReader(reader, 32))
	if response.Code != http.StatusPartialContent || response.Body.String() != expected || opens != fallbackOpens {
		t.Fatalf("response = %d %q, %d fallback readers; want 206 %q, %d readers", response.Code, response.Body.String(), opens, expected, fallbackOpens)
	}
}
