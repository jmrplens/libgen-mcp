package libgen

import (
	"context"
	"errors"
	"os"
	"sync"
)

// errNoIdentifier is returned by FetchToTemp when the item carries neither an md5
// nor a DOI, so there is nothing to key the fetch (or its cache entry) on.
var errNoIdentifier = errors.New("item has no md5 or doi to fetch")

// noopRelease is a release func that does nothing; it is returned alongside an
// error so callers can always defer release() unconditionally.
func noopRelease() {
	// Intentionally empty: there is no cached file or refcount to release.
}

// FetchToTemp downloads the item to a server-side temp file (reusing a cached
// copy when the same identifier was fetched recently) and returns the path plus a
// release func the caller MUST call when done. release drops the cache refcount so
// the file becomes eligible for eviction; it is safe to call more than once. The
// returned file is named with its correct extension (DownloadItem derives it), so
// a paginated read can dispatch on the extension. On error the returned path is
// empty and release is a no-op.
//
// An optional progress callback reports the transfer the same way DownloadItem
// does, for the read path that would otherwise fetch a large file in silence.
// Only the first callback is used, and a cache hit reports nothing because
// nothing is transferred.
func (c *Client) FetchToTemp(ctx context.Context, item Item, progress ...ProgressFunc) (path string, release func(), err error) {
	// Checked here as well as in DownloadItem, which this would call: refusing up
	// front means no temp directory is created and no cached copy is handed out,
	// so a deployment that does not fetch files serves none it fetched earlier.
	if fetchErr := c.ensureFetchAllowed(); fetchErr != nil {
		return "", noopRelease, fetchErr
	}
	key := item.MD5
	if key == "" {
		key = item.DOI
	}
	if key == "" {
		return "", noopRelease, errNoIdentifier
	}

	// Fast path: a recent fetch of the same identifier is still cached. get holds a
	// reference for us, so the file cannot be evicted until we release it.
	if cached, ok := c.tempCache.get(key); ok {
		return cached, c.releaseOnce(key, cached), nil
	}

	// Miss: download into a dedicated per-fetch temp dir so eviction can drop the
	// whole directory. An empty filename lets DownloadItem auto-name the file with
	// its correct extension. The directory lives under this process's read root
	// rather than loose in the temp directory, which is what lets Close and the
	// next start remove whatever the cache still held when the process ended. A
	// root that was removed from under the process is replaced, and the cache
	// forgets the files that went with it.
	tempDir, err := c.readRoot.fetchDir(c.tempCache.dropUnder)
	if err != nil {
		return "", noopRelease, err
	}
	// Progress is forwarded here for the same reason download reports it: a read
	// of a large PDF fetches the whole file first, and without this the client
	// waits on a silent multi-megabyte transfer. A cache hit returns above and
	// reports nothing, which is correct — nothing is being transferred.
	res, err := c.DownloadItem(ctx, item, tempDir, "", progress...)
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return "", noopRelease, err
	}

	// Resolve against the cache under a single lock: if a concurrent fetch filled
	// the same key while we downloaded, discard our copy and use theirs; otherwise
	// store ours. Either way the caller gets one reference and one release.
	stored, isNew := c.tempCache.getOrPut(ctx, key, res.Path, res.SizeBytes)
	if !isNew {
		_ = os.RemoveAll(tempDir)
	}
	return stored, c.releaseOnce(key, stored), nil
}

// Close removes every file FetchToTemp put on disk: what the cache still holds
// and the read root those files live under. It is for the end of the process;
// a read after it fetches again into a new root. Safe to call more than once.
func (c *Client) Close() {
	c.stopMirrorProbe()
	c.tempCache.purge()
	c.readRoot.close()
}

// releaseOnce returns a release closure that drops exactly one cache reference for
// key's entry at path on its first call and is a no-op on any subsequent call, so
// callers can defer it and also release early without double-decrementing.
func (c *Client) releaseOnce(key, path string) func() {
	var once sync.Once
	return func() { once.Do(func() { c.tempCache.release(key, path) }) }
}
