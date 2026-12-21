// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package remotestore implements a store.Store backed by an HTTP remote server,
// and an HTTP handler that serves the store API from a gomodfs.FS backend.
package remotestore

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pierrec/lz4/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/tailscale/gomodfs/store"
	"golang.org/x/sync/singleflight"
)

var errReadOnly = errors.New("remotestore: read-only store")

const (
	// defaultAttemptTimeout is the default per-attempt timeout for HTTP
	// requests to the remote store, so a hung replica fails over to another.
	defaultAttemptTimeout = 15 * time.Second

	// defaultRetryTimeout is the default total retry budget when the caller's
	// context has no deadline.
	defaultRetryTimeout = 60 * time.Second

	// defaultRetryInitialBackoff and defaultRetryMaxBackoff bound the
	// exponential backoff between retry attempts.
	defaultRetryInitialBackoff = 100 * time.Millisecond
	defaultRetryMaxBackoff     = 5 * time.Second
)

// Store is a store.Store implementation backed by an HTTP remote server.
type Store struct {
	BaseURL string       // e.g. "http://localhost:8090"
	Client  *http.Client // or nil for a default client

	// PrefetchInFlight is how many files GetFile prefetches at once (see
	// prefetch.go). Zero means a default; negative disables prefetching.
	PrefetchInFlight int

	// TempDir is the directory in which the Store makes its temporary
	// directory, which holds prefetched files until GetFile asks for them.
	// Their total size is bounded only by the space on its file system, so
	// it should be on one with room for them, such as a large tmpfs. Empty
	// means os.TempDir. Close removes the temporary directory.
	TempDir string

	// AttemptTimeout is the per-attempt timeout for HTTP requests to the remote
	// store, so a hung replica fails over to another. Zero means a default
	// (15s); negative disables per-attempt timeouts.
	AttemptTimeout time.Duration

	// RetryTimeout bounds how long a request retries on transport errors and
	// 5xx responses. Zero means the caller's context deadline if it has one, or
	// a default (60s) if not. Negative disables retries.
	RetryTimeout time.Duration

	// MetricRetries counts retried remote store HTTP requests.
	MetricRetries expvar.Int

	// MetricFailures counts foreground remote store HTTP requests that failed.
	MetricFailures expvar.Int

	sf singleflight.Group

	prefetchWG      sync.WaitGroup // tracks prefetch goroutines, for tests
	prefetchHits    atomic.Int64   // GetFile calls served by a prefetch
	prefetchFetches atomic.Int64   // files fetched by prefetches
	prefetchDrops   atomic.Int64   // prefetched files that couldn't be stored
	prefetchSeq     atomic.Int64   // for naming prefetched files' temporary files

	mu              sync.Mutex
	defaultClient   *http.Client                             // lazy-created client when Client is nil
	modmaps         map[store.ModuleVersion]*remoteModHandle // cached modmap per MV
	meta            map[metaKey][]byte                       // cached .info, .mod and .ziphash files
	tmpDir          string                                   // lazily made temporary directory; see TempDir
	prefetched      map[fileKey]*prefetchEntry               // prefetches no GetFile has taken
	prefetchedBytes int64                                    // sum of stored prefetched files' sizes
	prefetchSem     chan struct{}                            // limits prefetches in flight

	// If non-zero, these override defaultPrefetchBudgetFiles and
	// defaultPrefetchBudgetBytes, for tests.
	prefetchBudgetFiles int
	prefetchBudgetBytes int64
}

// RegisterMetrics registers the store's retry and failure counters as
// Prometheus metrics in reg.
func (s *Store) RegisterMetrics(reg *prometheus.Registry) {
	reg.MustRegister(
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "gomodfs_remotestore_retries",
			Help: "Total number of retried remote store HTTP requests.",
		}, func() float64 {
			return float64(s.MetricRetries.Value())
		}),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "gomodfs_remotestore_failures",
			Help: "Total number of failed remote store HTTP requests.",
		}, func() float64 {
			return float64(s.MetricFailures.Value())
		}),
	)
}

// PrefetchStats returns how many GetFile calls a prefetch served, how many
// files prefetches fetched, and how many prefetched files were dropped
// because they couldn't be stored (as when the temporary directory's file
// system is full).
func (s *Store) PrefetchStats() (hits, fetches, drops int64) {
	return s.prefetchHits.Load(), s.prefetchFetches.Load(), s.prefetchDrops.Load()
}

// tempDir returns the Store's temporary directory, making it if needed.
func (s *Store) tempDir() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tmpDir == "" {
		dir, err := os.MkdirTemp(s.TempDir, "gomodfs-remotestore-")
		if err != nil {
			return "", err
		}
		s.tmpDir = dir
	}
	return s.tmpDir, nil
}

// metaKey is the key of a cached metadata file: ext is "info", "mod" or
// "ziphash".
type metaKey struct {
	mv  store.ModuleVersion
	ext string
}

// Close cleans up temporary files and idle HTTP connections. It should be
// called when the store is no longer needed.
func (s *Store) Close() error {
	s.mu.Lock()
	dir := s.tmpDir
	c := s.defaultClient
	s.mu.Unlock()
	if c != nil {
		c.CloseIdleConnections()
	}
	if dir != "" {
		return os.RemoveAll(dir)
	}
	return nil
}

// maxIdleConnsPerHost is how many idle connections to the server the
// default client keeps. It should be at least the number of concurrent
// requests (one per WinFsp dispatcher thread, which is one per CPU).
const maxIdleConnsPerHost = 64

// client returns the HTTP client to use for requests to the remote store.
// When Store.Client is nil, it lazily initializes a per-Store client whose
// transport keeps enough idle connections per host for concurrent requests to
// reuse them rather than open a new connection per file.
func (s *Store) client() *http.Client {
	if s.Client != nil {
		return s.Client
	}
	s.mu.Lock()
	c := s.defaultClient
	if c == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConnsPerHost = maxIdleConnsPerHost
		tr.HTTP2 = &http.HTTP2Config{
			SendPingTimeout:  15 * time.Second,
			PingTimeout:      5 * time.Second,
			WriteByteTimeout: 15 * time.Second,
		}
		c = &http.Client{Transport: tr}
		s.defaultClient = c
	}
	s.mu.Unlock()
	return c
}

func (s *Store) attemptTimeout() time.Duration {
	if s.AttemptTimeout < 0 {
		return 0
	}
	return cmp.Or(s.AttemptTimeout, defaultAttemptTimeout)
}

// getOnceResult is the outcome of a single HTTP GET attempt.
type getOnceResult struct {
	body            []byte
	contentEncoding string
	statusCode      int
	status          string
	retryable       bool
	err             error
}

// doGetOnce performs a single HTTP GET request to reqURL with an optional
// per-attempt timeout. If isRetry is true, it requests a new connection rather
// than reusing a pooled one.
func (s *Store) doGetOnce(ctx context.Context, reqURL string, acceptLZ4 bool, isRetry bool) getOnceResult {
	attemptCtx := ctx
	if timeout := s.attemptTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(attemptCtx, "GET", reqURL, nil)
	if err != nil {
		return getOnceResult{err: err}
	}
	if acceptLZ4 {
		req.Header.Set("Accept-Encoding", "lz4")
	}
	if isRetry {
		// Force a fresh connection on retries, which also causes Go's HTTP/2
		// client connection pool to dial a new connection rather than reusing
		// one that may still have hung streams.
		req.Close = true
	}

	resp, err := s.client().Do(req)
	if err != nil {
		return getOnceResult{err: err, retryable: ctx.Err() == nil}
	}

	if resp.StatusCode == http.StatusOK {
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return getOnceResult{err: err, retryable: ctx.Err() == nil}
		}
		return getOnceResult{
			body:            body,
			contentEncoding: resp.Header.Get("Content-Encoding"),
			statusCode:      resp.StatusCode,
			status:          resp.Status,
		}
	}

	if resp.StatusCode >= 500 && resp.StatusCode <= 599 {
		// Close without draining so HTTP/1.1 tears down the connection instead
		// of returning it to the idle pool.
		resp.Body.Close()
		return getOnceResult{
			statusCode: resp.StatusCode,
			status:     resp.Status,
			retryable:  true,
		}
	}

	// Drain small non-retryable responses (such as 404) so the healthy
	// connection can be reused.
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	return getOnceResult{
		statusCode: resp.StatusCode,
		status:     resp.Status,
	}
}

// doGet fetches reqURL, retrying on transport errors and 5xx responses with
// exponential backoff and jitter when allowRetry is true. A 404 response is
// treated as a definitive answer and is neither retried nor counted as a
// failure.
func (s *Store) doGet(ctx context.Context, reqURL string, acceptLZ4 bool, allowRetry bool) (body []byte, contentEncoding string, statusCode int, status string, err error) {
	retryCtx := ctx
	canRetry := allowRetry && s.RetryTimeout >= 0
	if canRetry {
		if s.RetryTimeout > 0 {
			var cancel context.CancelFunc
			retryCtx, cancel = context.WithTimeout(ctx, s.RetryTimeout)
			defer cancel()
		} else if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			retryCtx, cancel = context.WithTimeout(ctx, defaultRetryTimeout)
			defer cancel()
		}
	}

	backoff := defaultRetryInitialBackoff
	maxBackoff := defaultRetryMaxBackoff

	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			// Drop idle connections before retrying so that HTTP/1.1 and HTTP/2
			// dial a fresh connection and perform a new DNS lookup.
			s.client().CloseIdleConnections()
		}

		res := s.doGetOnce(retryCtx, reqURL, acceptLZ4, attempt > 0)
		if res.err == nil && res.statusCode == http.StatusOK {
			return res.body, res.contentEncoding, res.statusCode, res.status, nil
		}
		if res.err == nil && res.statusCode == http.StatusNotFound {
			return nil, "", res.statusCode, res.status, nil
		}

		if !canRetry || !res.retryable || retryCtx.Err() != nil {
			if allowRetry {
				s.MetricFailures.Add(1)
			}
			if res.err != nil {
				return nil, "", 0, "", res.err
			}
			return nil, "", res.statusCode, res.status, nil
		}

		// Evict idle connections immediately after a retryable failure so that
		// concurrent and subsequent requests do not reuse dead connections to
		// the same replica.
		s.client().CloseIdleConnections()

		// Sleep with equal jitter in [backoff/2, backoff].
		half := max(backoff/2, 1)
		delay := half + time.Duration(rand.Int64N(int64(half)))
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-retryCtx.Done():
			timer.Stop()
			s.MetricFailures.Add(1)
			if ctx.Err() != nil {
				if res.err != nil {
					return nil, "", 0, "", fmt.Errorf("%w: %w", ctx.Err(), res.err)
				}
				return nil, "", 0, "", fmt.Errorf("%s: %w", res.status, ctx.Err())
			}
			if res.err != nil {
				return nil, "", 0, "", res.err
			}
			return nil, "", res.statusCode, res.status, nil
		}

		s.MetricRetries.Add(1)
		backoff = min(backoff*2, maxBackoff)
	}
}

// remoteModHandle is the ModHandle returned by GetZipRoot. It holds
// the parsed modmap (file metadata) and derived directory entries.
type remoteModHandle struct {
	mv    store.ModuleVersion
	files ModVersionMap             // path -> FileMeta
	dirs  map[string][]store.Dirent // dir path -> entries

	// classPaths are the sorted paths of the files of each prefetch class,
	// made when first needed, and prefetchQueued the paths that a prefetch
	// has queued, or that a GetFile fetched itself, so later prefetches
	// skip them. They're guarded by Store.mu.
	classPaths     [3][]string
	prefetchQueued map[string]bool
}

// CachedModules returns module versions that have been fetched via GetZipRoot.
func (s *Store) CachedModules(_ context.Context) ([]store.ModuleVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mvs := make([]store.ModuleVersion, 0, len(s.modmaps))
	for mv := range s.modmaps {
		mvs = append(mvs, mv)
	}
	return mvs, nil
}

// GetZipRoot fetches the modmap from the server (or returns a cached one),
// and returns a handle that can be used with Stat, Readdir, and GetFile.
func (s *Store) GetZipRoot(ctx context.Context, mv store.ModuleVersion) (store.ModHandle, error) {
	s.mu.Lock()
	if h, ok := s.modmaps[mv]; ok {
		s.mu.Unlock()
		return h, nil
	}
	s.mu.Unlock()

	vi, err, _ := s.sf.Do("modmap:"+mv.Module+"@"+mv.Version, func() (any, error) {
		return s.fetchModMap(ctx, mv)
	})
	if err != nil {
		return nil, err
	}
	return vi.(*remoteModHandle), nil
}

// fetchModMap fetches a module's file metadata map from the remote server,
// decompresses and decodes it, caches the result, and returns it.
func (s *Store) fetchModMap(ctx context.Context, mv store.ModuleVersion) (*remoteModHandle, error) {
	// Double-check cache inside singleflight.
	s.mu.Lock()
	if h, ok := s.modmaps[mv]; ok {
		s.mu.Unlock()
		return h, nil
	}
	s.mu.Unlock()

	escaped, err := mvToEscapedPath(mv)
	if err != nil {
		return nil, err
	}

	reqURL := s.BaseURL + modmapPrefix + escaped
	body, contentEncoding, statusCode, status, err := s.doGet(ctx, reqURL, true, true)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return nil, store.ErrCacheMiss
	}
	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("remotestore: modmap %v: %s", mv, status)
	}

	// Decompress LZ4 if the server sent it compressed.
	if contentEncoding == "lz4" {
		r := lz4.NewReader(bytes.NewReader(body))
		body, err = io.ReadAll(r)
		if err != nil {
			return nil, fmt.Errorf("remotestore: lz4 decompress: %w", err)
		}
	}

	var fmap ModVersionMap
	if err := json.Unmarshal(body, &fmap); err != nil {
		return nil, fmt.Errorf("remotestore: json decode modmap: %w", err)
	}

	h := &remoteModHandle{
		mv:    mv,
		files: fmap,
		dirs:  buildDirMap(fmap),
	}

	s.mu.Lock()
	if s.modmaps == nil {
		s.modmaps = make(map[store.ModuleVersion]*remoteModHandle)
	}
	s.modmaps[mv] = h
	s.mu.Unlock()

	return h, nil
}

// Stat returns file info for a path within a module version.
func (s *Store) Stat(_ context.Context, h store.ModHandle, filePath string) (fs.FileInfo, error) {
	rmh := h.(*remoteModHandle)

	if filePath == "" {
		// Root directory.
		return &remoteFileInfo{name: ".", mode: fs.ModeDir, isDir: true}, nil
	}

	// Check if it's a regular file.
	if fm, ok := rmh.files[filePath]; ok {
		name := path.Base(filePath)
		return &remoteFileInfo{name: name, size: fm.Size, mode: fm.Mode}, nil
	}

	// Check if it's a directory.
	if _, ok := rmh.dirs[filePath]; ok {
		name := path.Base(filePath)
		return &remoteFileInfo{name: name, mode: fs.ModeDir, isDir: true}, nil
	}

	return nil, os.ErrNotExist
}

// Readdir returns directory entries for a path within a module version.
func (s *Store) Readdir(_ context.Context, h store.ModHandle, dirPath string) ([]store.Dirent, error) {
	rmh := h.(*remoteModHandle)
	ents, ok := rmh.dirs[dirPath]
	if !ok {
		if dirPath == "" {
			return nil, nil // empty root
		}
		return nil, os.ErrNotExist
	}
	return ents, nil
}

// GetZipFileEntries returns the path and size of each file in a module
// version, sorted by path. It uses the cached modmap and does no I/O.
func (s *Store) GetZipFileEntries(_ context.Context, h store.ModHandle) ([]store.ZipFileEntry, error) {
	rmh := h.(*remoteModHandle)
	entries := make([]store.ZipFileEntry, 0, len(rmh.files))
	for p, fm := range rmh.files {
		entries = append(entries, store.ZipFileEntry{
			Path: p,
			Size: fm.Size,
		})
	}
	slices.SortFunc(entries, func(a, b store.ZipFileEntry) int {
		return cmp.Compare(a.Path, b.Path)
	})
	return entries, nil
}

// GetFile fetches a file's contents from the server, or returns them from
// a prefetch. The first GetFile of a file in a prefetch class of a module
// version starts prefetching its other files of that class.
func (s *Store) GetFile(ctx context.Context, h store.ModHandle, filePath string) ([]byte, error) {
	rmh := h.(*remoteModHandle)

	// Verify the file exists in the modmap.
	fm, ok := rmh.files[filePath]
	if !ok {
		if _, ok := rmh.dirs[filePath]; ok {
			return nil, store.ErrIsDir
		}
		return nil, os.ErrNotExist
	}

	if data, ok := s.takePrefetched(ctx, fileKey{rmh, filePath}); ok {
		return data, nil
	}
	s.maybePrefetch(ctx, rmh, classOf(filePath, fm.Size), filePath)
	return s.fetchFile(ctx, rmh, filePath, true)
}

// fetchFile fetches the contents of the file at filePath in rmh from the
// server. If allowRetry is true, transient errors and 5xx responses are retried.
func (s *Store) fetchFile(ctx context.Context, rmh *remoteModHandle, filePath string, allowRetry bool) ([]byte, error) {
	escaped, err := mvToEscapedPath(rmh.mv)
	if err != nil {
		return nil, err
	}

	reqURL := s.BaseURL + filePrefix + escaped + "?path=" + url.QueryEscape(filePath)
	body, _, statusCode, status, err := s.doGet(ctx, reqURL, false, allowRetry)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return nil, os.ErrNotExist
	}
	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("remotestore: get file %s in %v: %s", filePath, rmh.mv, status)
	}

	return body, nil
}

// GetInfoFile returns the .info metadata file for a module version.
func (s *Store) GetInfoFile(ctx context.Context, mv store.ModuleVersion) ([]byte, error) {
	return s.getMetaFile(ctx, mv, "info")
}

// GetModFile returns the .mod metadata file for a module version.
func (s *Store) GetModFile(ctx context.Context, mv store.ModuleVersion) ([]byte, error) {
	return s.getMetaFile(ctx, mv, "mod")
}

// GetZipHash returns the .ziphash metadata file for a module version.
func (s *Store) GetZipHash(ctx context.Context, h store.ModHandle) ([]byte, error) {
	rmh := h.(*remoteModHandle)
	return s.getMetaFile(ctx, rmh.mv, "ziphash")
}

// getMetaFile returns the metadata file with extension ext for mv.
//
// Metadata files never change for a module version, and the go command
// reads hundreds of them per invocation (each stat and open of one is a
// call here), so they're cached for the life of the Store. Misses aren't
// cached, as the server may get the module later.
func (s *Store) getMetaFile(ctx context.Context, mv store.ModuleVersion, ext string) ([]byte, error) {
	k := metaKey{mv, ext}
	s.mu.Lock()
	v, ok := s.meta[k]
	s.mu.Unlock()
	if ok {
		return v, nil
	}
	vi, err, _ := s.sf.Do("meta:"+mv.Module+"@"+mv.Version+"."+ext, func() (any, error) {
		v, err := s.fetchMetaFile(ctx, mv, ext)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.meta == nil {
			s.meta = make(map[metaKey][]byte)
		}
		s.meta[k] = v
		return v, nil
	})
	if err != nil {
		return nil, err
	}
	return vi.([]byte), nil
}

func (s *Store) fetchMetaFile(ctx context.Context, mv store.ModuleVersion, ext string) ([]byte, error) {
	escaped, err := mvToEscapedPath(mv)
	if err != nil {
		return nil, err
	}

	reqURL := s.BaseURL + metaPrefix + escaped + "." + ext
	body, _, statusCode, status, err := s.doGet(ctx, reqURL, false, true)
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNotFound {
		return nil, store.ErrCacheMiss
	}
	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("remotestore: get %s for %v: %s", ext, mv, status)
	}

	return body, nil
}

// PutModule is not supported on remotestore.
func (s *Store) PutModule(context.Context, store.ModuleVersion, store.PutModuleData) (store.ModHandle, error) {
	return nil, errReadOnly
}

// PutModFile is not supported on remotestore.
func (s *Store) PutModFile(context.Context, store.ModuleVersion, []byte) error {
	return errReadOnly
}

// PutInfoFile is not supported on remotestore.
func (s *Store) PutInfoFile(context.Context, store.ModuleVersion, []byte) error {
	return errReadOnly
}

// buildDirMap derives directory entries from a flat file map.
// It walks all file paths and registers each parent directory.
func buildDirMap(files ModVersionMap) map[string][]store.Dirent {
	dirs := make(map[string][]store.Dirent)
	dirSet := make(map[string]map[string]bool) // dir -> set of child names already added

	for filePath, fm := range files {
		// Add the file itself to its parent directory.
		dir := path.Dir(filePath)
		if dir == "." {
			dir = ""
		}
		name := path.Base(filePath)

		if dirSet[dir] == nil {
			dirSet[dir] = make(map[string]bool)
		}
		if !dirSet[dir][name] {
			dirSet[dir][name] = true
			dirs[dir] = append(dirs[dir], store.Dirent{
				Name: name,
				Mode: fm.Mode,
				Size: fm.Size,
			})
		}

		// Walk up the directory tree to ensure parent directories exist.
		child := dir
		for child != "" {
			parent := path.Dir(child)
			if parent == "." {
				parent = ""
			}
			childName := path.Base(child)

			if dirSet[parent] == nil {
				dirSet[parent] = make(map[string]bool)
			}
			if !dirSet[parent][childName] {
				dirSet[parent][childName] = true
				dirs[parent] = append(dirs[parent], store.Dirent{
					Name: childName,
					Mode: fs.ModeDir,
				})
			}
			child = parent
		}
	}

	return dirs
}

// remoteFileInfo implements fs.FileInfo for remotestore.
type remoteFileInfo struct {
	name  string
	size  int64
	mode  fs.FileMode
	isDir bool
}

func (fi *remoteFileInfo) Name() string       { return fi.name }
func (fi *remoteFileInfo) Size() int64        { return fi.size }
func (fi *remoteFileInfo) ModTime() time.Time { return store.FakeStaticFileTime }
func (fi *remoteFileInfo) IsDir() bool        { return fi.isDir }
func (fi *remoteFileInfo) Sys() any           { return nil }
func (fi *remoteFileInfo) Mode() fs.FileMode {
	if fi.isDir {
		return fi.mode | fs.ModeDir
	}
	return fi.mode
}

// Ensure Store implements store.Store at compile time.
var _ store.Store = (*Store)(nil)
