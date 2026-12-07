package api

import (
	"errors"
	"net/http"

	"server/torr"
	cacheState "server/torr/storage/state"

	"github.com/gin-gonic/gin"
)

// Action: get, preload, clear
type cacheReqJS struct {
	requestI
	Hash  string `json:"hash,omitempty"`
	Index int    `json:"index,omitempty"` // 0 loads the whole torrent, positive values are file IDs.
}

// cache godoc
//
//	@Summary		Inspect cache usage or manage manual disk cache
//	@Description	Return cache stats, start a manual disk cache download, or clear a torrent's manual disk cache.
//
//	@Tags			API
//
//	@Param			request	body	cacheReqJS	true	"Cache request. Use get for stats, preload for the specified torrent or file, or clear for the torrent's manual disk cache."
//
//	@Produce		json
//	@Security		BasicAuth
//	@Success		200	{object} state.CacheState	"Cache stats"
//	@Success		202	"Manual cache download accepted"
//	@Success		204	"Manual cache cleared"
//	@Router			/cache [post]
func cache(c *gin.Context) {
	var req cacheReqJS
	err := c.ShouldBindJSON(&req)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	switch req.Action {
	case "get":
		getCache(req, c)
	case "preload":
		preloadCache(req, c)
	case "clear":
		clearManualCache(req, c)
	default:
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "unknown cache action"})
	}
}

func getCache(req cacheReqJS, c *gin.Context) {
	if req.Hash == "" {
		c.AbortWithError(http.StatusBadRequest, errors.New("hash is empty"))
		return
	}
	tor := torr.GetTorrent(req.Hash)

	if tor != nil {
		st := tor.CacheState()
		haveStock := st != nil
		if !haveStock {
			st = &cacheState.CacheState{}
		}
		tor.IncludeManualCache(st)
		if !haveStock && st.ManualCache == nil {
			c.JSON(http.StatusOK, struct{}{})
			return
		}
		c.JSON(http.StatusOK, st)
	} else {
		c.Status(http.StatusNotFound)
	}
}

func preloadCache(req cacheReqJS, c *gin.Context) {
	if req.Hash == "" || req.Index < 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "a torrent hash and a nonnegative file index are required"})
		return
	}
	if err := torr.StartManualCache(req.Hash, req.Index); err != nil {
		writeManualCacheError(c, err)
		return
	}
	c.Status(http.StatusAccepted)
}

func clearManualCache(req cacheReqJS, c *gin.Context) {
	if req.Hash == "" || req.Index != 0 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "a torrent hash is required to clear the manual cache"})
		return
	}
	if err := torr.ClearManualCache(req.Hash); err != nil {
		writeManualCacheError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func writeManualCacheError(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, torr.ErrManualCacheTorrentNotFound):
		status = http.StatusNotFound
	case errors.Is(err, torr.ErrManualCacheBusy):
		status = http.StatusConflict
	case errors.Is(err, torr.ErrManualCacheQueueFull):
		status = http.StatusTooManyRequests
	case errors.Is(err, torr.ErrManualCacheUnavailable):
		status = http.StatusServiceUnavailable
	}
	c.AbortWithStatusJSON(status, gin.H{"error": err.Error()})
}
