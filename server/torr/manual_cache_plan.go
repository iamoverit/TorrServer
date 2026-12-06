package torr

import (
	"errors"
	"math"
	"sort"
	"strings"

	"github.com/anacrolix/torrent/metainfo"

	"server/utils"
)

type manualCachePlan struct {
	order   []int
	lengths map[int]int64
	size    int64
}

func planManualCache(info *metainfo.Info, index int, capacity int64) (manualCachePlan, error) {
	plan := manualCachePlan{lengths: make(map[int]int64)}
	if info == nil || info.PieceLength <= 0 || info.NumPieces() == 0 {
		return plan, errors.New("torrent has no data pieces")
	}

	type fileRange struct {
		path        string
		off, length int64
	}
	var files []fileRange
	var off int64
	for _, file := range info.UpvertedFiles() {
		if file.Length < 0 || file.Length > math.MaxInt64-off {
			return plan, errors.New("invalid torrent file length")
		}
		path := strings.Join(append([]string{info.BestName()}, file.BestPath()...), "/")
		files = append(files, fileRange{path, off, file.Length})
		off += file.Length
	}
	// File IDs in Torrent.Status use this same natural order, while piece
	// offsets are always taken from the original metainfo order.
	sort.Slice(files, func(i, j int) bool { return utils.CompareStrings(files[i].path, files[j].path) })
	if index < 0 || index > len(files) {
		return plan, errors.New("torrent file index is out of range")
	}
	if index > 0 {
		files = files[index-1 : index]
	}

filesInOrder:
	for _, file := range files {
		if file.length == 0 {
			continue
		}
		first, last := file.off/info.PieceLength, (file.off+file.length-1)/info.PieceLength
		if last >= int64(info.NumPieces()) {
			return plan, errors.New("torrent file exceeds its piece range")
		}
		for i := int(first); i <= int(last); i++ {
			if _, alreadySelected := plan.lengths[i]; alreadySelected {
				continue
			}
			length := info.Piece(i).Length()
			if length <= 0 {
				return plan, errors.New("invalid torrent piece length")
			}
			if length > capacity-plan.size {
				break filesInOrder
			}
			plan.order = append(plan.order, i)
			plan.lengths[i] = length
			plan.size += length
		}
	}
	if plan.size == 0 {
		return plan, errors.New("no data pieces fit in the manual cache for this selection")
	}
	return plan, nil
}
