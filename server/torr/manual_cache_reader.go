package torr

import (
	"context"
	"errors"
	"io"
	"os"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"server/torr/storage/manualcache"
)

func (t *Torrent) newHTTPStreamReader(ctx context.Context, file *torrent.File, responsive bool) (io.ReadSeekCloser, error) {
	open := func() (io.ReadSeekCloser, error) {
		reader := t.NewReader(file)
		if reader == nil {
			return nil, errors.New("cannot create torrent reader")
		}
		reader.SetContext(ctx)
		if responsive {
			reader.SetResponsive()
		}
		return &streamReader{ReadSeeker: reader, close: func() { t.CloseReader(reader) }}, nil
	}
	if t.bt != nil {
		tor := file.Torrent()
		if info := tor.Info(); info != nil && info.PieceLength > 0 {
			if store := t.bt.manual.streamStore(tor.InfoHash()); store != nil {
				return &manualCacheReader{
					store: store, hash: tor.InfoHash(), pieceLength: info.PieceLength,
					fileOffset: file.Offset(), length: file.Length(), open: open,
				}, nil
			}
		}
	}
	return open()
}

type streamReader struct {
	io.ReadSeeker
	close func()
}

func (r *streamReader) Close() error {
	r.close()
	return nil
}

type manualCacheReader struct {
	store       *manualcache.Store
	hash        metainfo.Hash
	pieceLength int64
	fileOffset  int64
	length      int64
	pos         int64

	open     func() (io.ReadSeekCloser, error)
	fallback io.ReadSeekCloser
	basePos  int64
}

func (r *manualCacheReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.pos >= r.length {
		return 0, io.EOF
	}
	offset := r.fileOffset + r.pos
	index, within := int(offset/r.pieceLength), offset%r.pieceLength
	// A fallback read must stop before the next piece so it has a chance
	// to be served from the manual cache first.
	p = p[:min(int64(len(p)), r.length-r.pos, r.pieceLength-within)]
	if n, err := r.store.ReadAt(r.hash, index, p, within); err == nil && n == len(p) {
		// Unregister the normal reader during disk hits to drop its old priorities.
		_ = r.Close()
		r.pos += int64(n)
		return n, nil
	}
	if r.fallback == nil {
		reader, err := r.open()
		if err != nil {
			return 0, err
		}
		r.fallback, r.basePos = reader, 0
	}
	if r.basePos != r.pos {
		pos, err := r.fallback.Seek(r.pos, io.SeekStart)
		if err != nil {
			return 0, err
		}
		r.basePos = pos
	}
	n, err := r.fallback.Read(p)
	r.pos += int64(n)
	r.basePos += int64(n)
	return n, err
}

func (r *manualCacheReader) Seek(offset int64, whence int) (int64, error) {
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = r.pos
	case io.SeekEnd:
		base = r.length
	default:
		return 0, os.ErrInvalid
	}
	pos := base + offset
	if pos < 0 || (offset > 0 && pos < base) {
		return 0, os.ErrInvalid
	}
	r.pos = pos
	return r.pos, nil
}

func (r *manualCacheReader) Close() error {
	if r.fallback == nil {
		return nil
	}
	err := r.fallback.Close()
	r.fallback = nil
	return err
}
