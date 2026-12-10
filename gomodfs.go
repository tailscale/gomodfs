// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package gomodfs

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"expvar"
	"fmt"
	"io"
	"iter"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tailscale/gomodfs/internal/lru"
	"github.com/tailscale/gomodfs/internal/synthzip"
	"github.com/tailscale/gomodfs/stats"
	"github.com/tailscale/gomodfs/store"
	"golang.org/x/mod/module"
	"golang.org/x/mod/sumdb/dirhash"
	"golang.org/x/sync/singleflight"
	"tailscale.com/types/result"
	"tailscale.com/util/set"
	"tailscale.com/util/testenv"
)

const (
	statusFile = ".gomodfs-status"
)

// FS is the gomodfs filesystem.
type FS struct {
	Store store.Store

	Stats  *stats.Stats // or nil if stats are not enabled
	Client *http.Client // or nil to use default client

	sf singleflight.Group

	// ModuleProxyURL is the URL of the Go module proxy to use.
	// If empty, "https://proxy.golang.org" is used.
	// It should not have a trailing slash.
	// It is ignored if ModuleProxyURLs is non-empty.
	ModuleProxyURL string

	// ModuleProxyURLs optionally specifies an ordered list of Go
	// module proxy URLs. Each download is attempted against each
	// proxy in order, moving on to the next after any error, whether
	// a network error or a non-200 HTTP status. The URLs should not
	// have trailing slashes. If empty, ModuleProxyURL is used.
	ModuleProxyURLs []string

	Logf func(format string, args ...any) // if non-nil, alternate logger to use

	Verbose bool

	// ReadOnly, if true, prevents the FS from downloading modules on cache miss.
	// When set, ErrCacheMiss is returned directly instead of attempting downloads.
	ReadOnly bool

	// FileCacheSize specifies the file cache size to use.
	// If zero, a default size is used.
	FileCacheSize int64

	// Metrics for Prometheus:

	MetricFileContentCacheHit  expvar.Int `type:"counter" name:"file_content_cache_hit" help:"number of file content cache hits"`
	MetricFileContentCacheMiss expvar.Int `type:"counter" name:"file_content_cache_miss" help:"number of file content cache misses"`
	MetricFileContentCacheFill expvar.Int `type:"counter" name:"file_content_cache_fill" help:"number of file content cache fills"`
	MetricFileEntryCount       expvar.Int `type:"gauge" name:"file_content_entry_count" help:"current number of file entries in the file content cache"`
	MetricBlobEntryCount       expvar.Int `type:"gauge" name:"blob_entry_count" help:"current number of blob entries in the blob cache"`
	MetricBlobEntrySize        expvar.Int `type:"gauge" name:"blob_entry_size" help:"current total size of all blob entries in the blob cache"`

	mu             sync.RWMutex
	zipRootCache   map[store.ModuleVersion]modHandleCacheEntry
	modVerHash     map[modVerHash]store.ModuleVersion // nil until first used
	pathHashTarget map[pathHash]handleTarget          // nil until first used

	// knownDirs maps a slash-separated directory path outside of any
	// module's zip contents (such as "" for the root, "github.com", or
	// "github.com/dblohm7") to the set of subdirectory names known to exist
	// within it (such as "wingoes@v0.0.0-20260526185140-fb298caac7ca").
	// It is derived from the module versions known to the store and is
	// used to answer directory listings, which would otherwise be empty
	// because gomodfs can't enumerate every module that exists.
	// It is nil until first used, and is populated at the same time as
	// modVerHash and pathHashTarget.
	knownDirs map[string]map[string]bool

	statusCache *statusMeta

	// handle maps from an NFS handle to the path it corresponds to.
	//
	// TODO(bradfitz): LRU-ify this. this was once load bearing but it's now a
	// cache now that all handles can map back to a handleTarget anyway
	handle map[handle]handleTarget

	entCache  lru.Cache[handle, *readCacheEntry]
	blobCache lru.Cache[blobHash, []byte]
	blobCount map[blobHash]int // ref count of blobHash in entCache

	// pathContentsMu guards pathContents.
	pathContentsMu sync.Mutex
	// pathContents caches file contents by path, for GetFileContents. Its
	// sizes are in bytes, and it's lazily set up with a MaxSize of
	// GetFileCacheSize.
	pathContents lru.Cache[pathContentsKey, []byte]

	// zipArchivesMu guards zipArchives and zipFiles.
	zipArchivesMu sync.Mutex
	// zipArchives caches synthetic zip archives by module version, so that
	// each read or stat of a .zip file does not make the archive again.
	zipArchives lru.Cache[store.ModuleVersion, *synthzip.Archive]
	// zipFiles caches the contents of files that zip archives read. Its sizes
	// are in bytes, with a MaxSize of zipFileCacheSize. It is not the
	// pathContents cache, because NFS has its own cache, and the two caches
	// together could use twice the configured memory.
	zipFiles lru.Cache[pathContentsKey, []byte]
}

// maxZipArchives is the maximum number of archives in FS.zipArchives. An
// archive holds only file metadata, so it is small.
const maxZipArchives = 64

// zipFileCacheSize is the MaxSize in bytes of FS.zipFiles. Clients read a zip
// in chunks, so a file must stay in the cache while it is read. Module files
// are much smaller than this.
const zipFileCacheSize = 256 << 20

// pathContentsKey is the key of FS.pathContents.
type pathContentsKey struct {
	mv   store.ModuleVersion
	path string // slash-separated path within the module
}

// GetStore returns the underlying store.Store.
func (fs *FS) GetStore() store.Store { return fs.Store }

func (fs *FS) GetFileCacheSize() int64 {
	const defaultFileCacheSize = 2 << 30
	return cmp.Or(fs.FileCacheSize, defaultFileCacheSize)
}

// GetFileContents returns the contents of the file at path in module
// version mv, whose handle is mh.
//
// Unlike fs.Store.GetFile, it caches the contents, keeping up to
// GetFileCacheSize bytes, for servers that read files by path. (NFS
// caches by handle instead; see getFileContents on NFSHandler.) WinFsp
// needs it because Windows drops a file's cached data once no process has
// it open, so without this, each go command that read a file would get it
// from the store again. The remote store API's handler uses it so that
// clients reading the same file don't each cost a store read.
func (fs *FS) GetFileContents(ctx context.Context, mv store.ModuleVersion, mh store.ModHandle, path string) ([]byte, error) {
	k := pathContentsKey{mv, path}
	fs.pathContentsMu.Lock()
	v, ok := fs.pathContents.GetOk(k)
	fs.pathContentsMu.Unlock()
	if ok {
		fs.MetricFileContentCacheHit.Add(1)
		return v, nil
	}
	fs.MetricFileContentCacheMiss.Add(1)

	sp := fs.Stats.StartSpan("get-file-contents-miss")
	v, err := fs.Store.GetFile(ctx, mh, path)
	sp.End(err)
	if err != nil {
		return nil, err
	}

	fs.MetricFileContentCacheFill.Add(1)
	fs.pathContentsMu.Lock()
	defer fs.pathContentsMu.Unlock()
	if fs.pathContents.EntrySize == nil {
		fs.pathContents.EntrySize = func(_ pathContentsKey, v []byte) int64 { return int64(len(v)) }
		fs.pathContents.MaxSize = fs.GetFileCacheSize()
	}
	fs.pathContents.Set(k, v)
	return v, nil
}

func hashModVersion(mv store.ModuleVersion) (ret modVerHash) {
	s := sha256.New()
	io.WriteString(s, mv.Module)
	io.WriteString(s, "\x00")
	io.WriteString(s, mv.Version)
	s.Sum(ret[:0])
	return
}

type modHandleCacheEntry struct {
	h        store.ModHandle
	lastUsed *atomic.Int64 // unix seconds
}

func (fs *FS) client() *http.Client {
	return cmp.Or(fs.Client, http.DefaultClient)
}

func (fs *FS) moduleProxyURLs() []string {
	if len(fs.ModuleProxyURLs) > 0 {
		urls := make([]string, len(fs.ModuleProxyURLs))
		for i, u := range fs.ModuleProxyURLs {
			urls[i] = strings.TrimSuffix(u, "/")
		}
		return urls
	}
	if fs.ModuleProxyURL != "" {
		return []string{strings.TrimSuffix(fs.ModuleProxyURL, "/")}
	}
	return []string{"https://proxy.golang.org"}
}

// modURLBases returns the "<proxy>/<module>/@v/<version>" URL prefix
// of the given module version for each configured module proxy, in
// the order they should be tried.
func (fs *FS) modURLBases(mv store.ModuleVersion) ([]string, error) {
	escMod, err := module.EscapePath(mv.Module)
	if err != nil {
		return nil, fmt.Errorf("failed to escape module name %q: %w", mv.Module, err)
	}
	escVer, err := module.EscapeVersion(mv.Version)
	if err != nil {
		return nil, fmt.Errorf("failed to escape version %q: %w", mv.Version, err)
	}
	proxies := fs.moduleProxyURLs()
	bases := make([]string, len(proxies))
	for i, p := range proxies {
		bases[i] = p + "/" + escMod + "/@v/" + escVer
	}
	return bases, nil
}

func (fs *FS) downloadModFile(ctx context.Context, mv store.ModuleVersion) ([]byte, error) {
	return fs.downloadMetaFile(ctx, mv, "mod", fs.Store.PutModFile)
}

func (fs *FS) downloadInfoFile(ctx context.Context, mv store.ModuleVersion) ([]byte, error) {
	return fs.downloadMetaFile(ctx, mv, "info", fs.Store.PutInfoFile)
}

// downloadMetaFile downloads the ".mod" or ".info" file (per ext) of
// the given module version from the first configured module proxy
// that can serve it and stores it with put.
func (fs *FS) downloadMetaFile(ctx context.Context, mv store.ModuleVersion, ext string, put func(context.Context, store.ModuleVersion, []byte) error) (_ []byte, err error) {
	sp := fs.Stats.StartSpan("download-" + ext + "-file")
	defer func() { sp.End(err) }()

	ctx = context.Background() // TODO(bradfitz): make a singleflight variant that refcounts context lifetime

	vi, err, _ := fs.sf.Do("download-"+ext+":"+mv.Module+"@"+mv.Version, func() (any, error) {
		urlBases, err := fs.modURLBases(mv)
		if err != nil {
			return nil, err
		}
		var errs []error
		for _, urlBase := range urlBases {
			urlStr := urlBase + "." + ext

			data, err := fs.netSlurp(ctx, urlStr)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to download %q: %w", urlStr, err))
				continue
			}
			if err := put(ctx, mv, data); err != nil {
				return nil, fmt.Errorf("failed to store %s file for %q: %w", ext, mv, err)
			}
			return data, nil
		}
		if allNotFoundStatus(errs) {
			return nil, fmt.Errorf("%w: %w", store.ErrCacheMiss, errors.Join(errs...))
		}
		return nil, errors.Join(errs...)
	})
	if err != nil {
		return nil, err
	}
	return vi.([]byte), nil
}

func (fs *FS) netLogf(format string, arg ...any) {
	if testenv.InTest() && fs.Client != nil {
		format = "[fake-network] " + format
	}
	fs.logf(format, arg...)
}

func (fs *FS) logf(format string, arg ...any) {
	if fs.Logf != nil {
		fs.Logf(format, arg...)
	} else {
		log.Printf(format, arg...)
	}
}

func (fs *FS) downloadZip(ctx context.Context, mv store.ModuleVersion) (store.ModHandle, error) {
	baseURLs, err := fs.modURLBases(mv)
	if err != nil {
		return nil, err
	}

	// A module version's zip, info, and mod files must all come from
	// the same proxy, so any error moves the whole set to the next
	// proxy rather than mixing sources.
	var download map[string][]byte // extension (zip, info, mod) -> data
	var errs []error
	for _, baseURL := range baseURLs {
		download, err = fs.downloadZipSet(ctx, baseURL)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		break
	}
	if download == nil {
		if allNotFoundStatus(errs) {
			return nil, fmt.Errorf("%w: %w", store.ErrCacheMiss, errors.Join(errs...))
		}
		return nil, errors.Join(errs...)
	}

	zr, err := zip.NewReader(bytes.NewReader(download["zip"]), int64(len(download["zip"])))
	if err != nil {
		return nil, fmt.Errorf("failed to unzip module data: %w", err)
	}

	put := store.PutModuleData{
		InfoFile: download["info"],
		ModFile:  download["mod"],
		Files:    make([]store.PutFile, 0, len(zr.File)),
	}

	fileNames := make([]string, 0, len(zr.File))
	zipOfFile := map[string]*zip.File{}
	for _, f := range zr.File {
		fileNames = append(fileNames, f.Name)
		zipOfFile[f.Name] = f
	}

	zipHash, err := dirhash.Hash1(fileNames, func(name string) (io.ReadCloser, error) {
		f := zipOfFile[name]
		if f == nil {
			return nil, fmt.Errorf("file %q not found in zip", name) // should never happen
		}
		return f.Open()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to hash zip contents: %w", err)
	}
	put.ZipHash = []byte(zipHash)

	for _, f := range zr.File {
		put.Files = append(put.Files, putFile{
			path: f.Name[len(mv.Module)+len("@")+len(mv.Version)+len("/"):], // remove module name and version prefix
			zf:   f,
		})
	}
	if mv.Module == toolchainModule {
		put.Files = addToolchainGoMods(put.Files)
	}

	return fs.Store.PutModule(ctx, mv, put)
}

// toolchainModule is the module path of the Go toolchain zips that cmd/go
// downloads for GOTOOLCHAIN switching. See https://go.dev/doc/toolchain.
const toolchainModule = "golang.org/toolchain"

// addToolchainGoMods returns files with a "go.mod" copy added beside
// each "_go.mod" file that lacks one.
//
// Toolchain zips ship their go.mod files renamed to _go.mod (so the module
// zip doesn't contain nested modules), and after downloading a toolchain,
// cmd/go copies each _go.mod back to go.mod in the module cache. That
// requires making module cache directories writable, which fails on our
// read-only filesystem. But cmd/go skips that step if src/go.mod already
// exists with the same size as src/_go.mod, so we provide the copies
// ourselves.
func addToolchainGoMods(files []store.PutFile) []store.PutFile {
	have := set.Set[string]{}
	for _, f := range files {
		have.Add(f.Path())
	}
	for _, f := range files {
		dir, ok := strings.CutSuffix(f.Path(), "_go.mod")
		if !ok || (dir != "" && !strings.HasSuffix(dir, "/")) {
			continue
		}
		if !have.Contains(dir + "go.mod") {
			files = append(files, renamedPutFile{f, dir + "go.mod"})
		}
	}
	return files
}

// removeToolchainGoMods returns entries without the "go.mod" copies that
// addToolchainGoMods added, so that a zip made from the entries has the
// same contents (and the same hash) as the original toolchain zip.
//
// Toolchain zips do not contain a go.mod beside an _go.mod, so each
// go.mod beside an _go.mod is a copy.
func removeToolchainGoMods(entries []store.ZipFileEntry) []store.ZipFileEntry {
	have := set.Set[string]{}
	for _, e := range entries {
		have.Add(e.Path)
	}
	return slices.DeleteFunc(entries, func(e store.ZipFileEntry) bool {
		dir, ok := strings.CutSuffix(e.Path, "go.mod")
		if !ok || (dir != "" && !strings.HasSuffix(dir, "/")) {
			return false
		}
		return have.Contains(dir + "_go.mod")
	})
}

// renamedPutFile is a PutFile with a different path.
type renamedPutFile struct {
	store.PutFile
	path string
}

func (f renamedPutFile) Path() string { return f.path }

// downloadZipSet downloads a module version's zip, info, and mod
// files from the module proxy URL prefix baseURL.
func (fs *FS) downloadZipSet(ctx context.Context, baseURL string) (map[string][]byte, error) {
	download := map[string][]byte{} // extension (zip, info, mod) -> data
	for _, ext := range []string{"zip", "info", "mod"} {
		urlStr := baseURL + "." + ext
		sp := fs.Stats.StartSpan("net-downloadZip-ext-" + ext)
		data, err := fs.netSlurp(ctx, urlStr)
		sp.End(err)
		if err != nil {
			return nil, fmt.Errorf("failed to download %q: %w", urlStr, err)
		}
		download[ext] = data
	}
	return download, nil
}

type putFile struct {
	path string
	zf   *zip.File
}

func (pf putFile) Path() string                 { return pf.path }
func (pf putFile) Size() int64                  { return int64(pf.zf.UncompressedSize64) }
func (pf putFile) Open() (io.ReadCloser, error) { return pf.zf.Open() }
func (pf putFile) Mode() os.FileMode            { return pf.zf.Mode() }

// httpStatusError is returned by netSlurp for non-200 HTTP responses.
type httpStatusError struct {
	url        string
	statusCode int
	status     string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("failed to download %q: %s", e.url, e.status)
}

// isNotFoundStatus reports whether err wraps an HTTP 404 or 410 status error
// from an upstream server.
func isNotFoundStatus(err error) bool {
	var se *httpStatusError
	if !errors.As(err, &se) {
		return false
	}
	return se.statusCode == http.StatusNotFound || se.statusCode == http.StatusGone
}

// allNotFoundStatus reports whether errs is non-empty and every error in it
// wraps an HTTP 404 or 410 status error.
func allNotFoundStatus(errs []error) bool {
	if len(errs) == 0 {
		return false
	}
	for _, err := range errs {
		if !isNotFoundStatus(err) {
			return false
		}
	}
	return true
}

func (fs *FS) netSlurp(ctx0 context.Context, urlStr string) (ret []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx0, 30*time.Second)
	defer cancel()

	t0 := time.Now()
	defer func() {
		if err != nil && ctx0.Err() == nil {
			fs.logf("netSlurp(%q) failed: %v", urlStr, err)
		} else if err == nil {
			fs.netLogf("downloaded %s (%d bytes) in %v", urlStr, len(ret), time.Since(t0).Round(time.Millisecond))
		}
	}()

	fs.netLogf("starting download of %q ...", urlStr)

	req, err := http.NewRequestWithContext(ctx, "GET", urlStr, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request for %q: %w", urlStr, err)
	}
	res, err := fs.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to download %q: %w", urlStr, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, &httpStatusError{
			url:        urlStr,
			statusCode: res.StatusCode,
			status:     res.Status,
		}
	}
	return io.ReadAll(res.Body)
}

func (fs *FS) getZipRootCached(mv store.ModuleVersion) (mh store.ModHandle, ok bool) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	ent, ok := fs.zipRootCache[mv]
	if !ok {
		return nil, false
	}
	ent.lastUsed.Store(time.Now().Unix())
	return ent.h, true
}

func (fs *FS) setZipRootCache(mv store.ModuleVersion, h store.ModHandle) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.zipRootCache == nil {
		fs.zipRootCache = make(map[store.ModuleVersion]modHandleCacheEntry)
	}
	if fs.modVerHash != nil {
		// If it's already initialized, add new stuff to it.
		// Otherwise if it's nil, it'll get populated later.
		fs.modVerHash[hashModVersion(mv)] = mv
		fs.addModuleVersionPathsLocked(mv)
	}
	now := new(atomic.Int64)
	now.Store(time.Now().Unix())
	fs.zipRootCache[mv] = modHandleCacheEntry{
		h:        h,
		lastUsed: now,
	}
	if fs.Verbose {
		log.Printf("added zip root for %v to cache", mv)
	}
}

func (fs *FS) getZipRoot(ctx context.Context, mv store.ModuleVersion) (mh store.ModHandle, err error) {
	mh, ok := fs.getZipRootCached(mv)
	if ok {
		return mh, nil
	}

	span := fs.Stats.StartSpan("get-zip-root")
	defer func() { span.End(err) }()

	ctx = context.Background() // TODO(bradfitz): make a singleflight variant that refcounts context lifetime

	rooti, err, _ := fs.sf.Do("get-zip-root:"+mv.Module+"@"+mv.Version, func() (any, error) {
		mh, ok := fs.getZipRootCached(mv)
		if ok {
			return mh, nil
		}

		// Special case for the Tailscale Go toolchain.
		if mv.Module == "github.com/tailscale/go" && strings.HasPrefix(mv.Version, "tsgo-") {
			parts := strings.SplitN(mv.Version, "-", 4)
			if len(parts) != 4 {
				return nil, fmt.Errorf("invalid tsgo version %q", mv.Version)
			}
			goos, goarch, commitHash := parts[1], parts[2], parts[3]
			_, root, err := fs.getTailscaleGoRoot(ctx, goos, goarch, commitHash)
			if err != nil {
				return nil, fmt.Errorf("failed to get Tailscale Go root for %q: %w", mv.Version, err)
			}
			fs.setZipRootCache(mv, root)
			return root, nil
		}

		root, err := fs.Store.GetZipRoot(ctx, mv)
		if err == nil && mv.Module == toolchainModule && !fs.ReadOnly {
			// Toolchains stored before addToolchainGoMods existed lack
			// the go.mod copies that cmd/go needs. Re-download them.
			if _, serr := fs.Store.Stat(ctx, root, "src/go.mod"); errors.Is(serr, os.ErrNotExist) {
				err = store.ErrCacheMiss
			}
		}
		if err == nil {
			fs.setZipRootCache(mv, root)
			return root, nil
		}
		if !errors.Is(err, store.ErrCacheMiss) {
			return nil, fmt.Errorf("failed to get zip root for %v: %w", mv, err)
		}
		if fs.ReadOnly {
			return nil, store.ErrCacheMiss
		}

		span := fs.Stats.StartSpan("get-zip-root-cache-fill")
		root, err = fs.downloadZip(ctx, mv)
		span.End(err)
		if err != nil {
			return nil, err
		}

		fs.setZipRootCache(mv, root)
		return root, nil
	})
	if err != nil {
		return nil, err
	}
	return rooti.(store.ModHandle), nil
}

// GetZipRootOrDownload returns a ModHandle for the given module version,
// downloading it from the module proxy if not already cached.
// This is an exported wrapper around getZipRoot for use by the remotestore handler.
func (fs *FS) GetZipRootOrDownload(ctx context.Context, mv store.ModuleVersion) (store.ModHandle, error) {
	return fs.getZipRoot(ctx, mv)
}

// GetMetaFileByExt returns the metadata file for the given extension ("mod", "ziphash", "info"),
// downloading it if not cached. This is an exported wrapper for use by the remotestore handler.
func (fs *FS) GetMetaFileByExt(ctx context.Context, mv store.ModuleVersion, ext string) ([]byte, error) {
	return fs.getMetaFileByExt(ctx, mv, ext)
}

// ext is one of "mod", "ziphash", "info". For "zip", use getZipArchive.
func (fs *FS) getMetaFileByExt(ctx context.Context, mv store.ModuleVersion, ext string) ([]byte, error) {
	switch ext {
	case "mod":
		return fs.getModFile(ctx, mv)
	case "ziphash":
		return fs.getZiphash(ctx, mv)
	case "info":
		return fs.getInfoFile(ctx, mv)
	}
	return nil, fmt.Errorf("unknown meta file extension %q", ext)
}

func (fs *FS) getModFile(ctx context.Context, mv store.ModuleVersion) (data []byte, err error) {
	return fs.getMetaFile(ctx, mv, "mod", fs.Store.GetModFile, fs.downloadModFile)
}
func (fs *FS) getInfoFile(ctx context.Context, mv store.ModuleVersion) (data []byte, err error) {
	return fs.getMetaFile(ctx, mv, "info", fs.Store.GetInfoFile, fs.downloadInfoFile)
}

func (fs *FS) getMetaFile(ctx context.Context, mv store.ModuleVersion, ext string,
	getFromStore,
	downloadAndFill func(context.Context, store.ModuleVersion) ([]byte, error)) (data []byte, err error) {

	v, err := getFromStore(ctx, mv)
	if err == nil {
		return v, nil
	}
	if !errors.Is(err, store.ErrCacheMiss) {
		return nil, fmt.Errorf("failed to get %s file for %v: %w", ext, mv, err)
	}
	if fs.ReadOnly {
		return nil, store.ErrCacheMiss
	}
	v, err = downloadAndFill(ctx, mv)
	if err != nil {
		if errors.Is(err, store.ErrCacheMiss) {
			return nil, err
		}
		log.Printf("failed to download %s for %v: %v", ext, mv, err)
		return nil, syscall.EIO
	}
	return v, nil
}

func (fs *FS) getZiphash(ctx context.Context, mv store.ModuleVersion) (data []byte, err error) {
	zr, err := fs.getZipRoot(ctx, mv)
	if err != nil {
		log.Printf("Failed to get zip root for %v: %v", mv, err)
		return nil, err
	}
	return fs.Store.GetZipHash(ctx, zr)
}

// getZipArchive returns a synthetic zip archive for the given module version.
// The archive holds only metadata. Its ReadAt reads file contents only when
// they are necessary.
//
// The archive is cached and shared. Reads from the archive use
// context.Background, because the archive can outlive ctx.
//
// If the module is too large for a ZIP32 archive, the error is
// synthzip.ErrTooLarge, and the frontends tell clients that the .zip file
// does not exist. Then "go mod verify" verifies the extracted module
// directory against the .ziphash, as it does when the .zip file is missing.
func (fs *FS) getZipArchive(ctx context.Context, mv store.ModuleVersion) (*synthzip.Archive, error) {
	fs.zipArchivesMu.Lock()
	a, ok := fs.zipArchives.GetOk(mv)
	fs.zipArchivesMu.Unlock()
	if ok {
		return a, nil
	}

	ai, err, _ := fs.sf.Do("zip-archive:"+mv.Module+"@"+mv.Version, func() (any, error) {
		a, err := fs.newZipArchive(context.Background(), mv)
		if err != nil {
			return nil, err
		}
		fs.zipArchivesMu.Lock()
		defer fs.zipArchivesMu.Unlock()
		fs.zipArchives.MaxSize = maxZipArchives
		fs.zipArchives.Set(mv, a)
		return a, nil
	})
	if err != nil {
		return nil, err
	}
	return ai.(*synthzip.Archive), nil
}

func (fs *FS) newZipArchive(ctx context.Context, mv store.ModuleVersion) (*synthzip.Archive, error) {
	mh, err := fs.getZipRoot(ctx, mv)
	if err != nil {
		return nil, err
	}
	entries, err := fs.Store.GetZipFileEntries(ctx, mh)
	if err != nil {
		return nil, fmt.Errorf("GetZipFileEntries for %v: %w", mv, err)
	}
	if mv.Module == toolchainModule {
		entries = removeToolchainGoMods(entries)
	}

	// Module zip files have paths like "module@version/path".
	prefix := mv.Module + "@" + mv.Version + "/"

	files := make([]synthzip.File, len(entries))
	for i, e := range entries {
		files[i] = synthzip.File{
			Name: prefix + e.Path,
			Size: e.Size,
		}
	}

	return synthzip.New(files, func(name string) ([]byte, error) {
		// Strip the module@version/ prefix to get the store path.
		return fs.getZipFileContents(mv, mh, strings.TrimPrefix(name, prefix))
	})
}

// getZipFileContents returns the contents of the file at path in module
// version mv, for reads of the synthetic zip. It caches the contents in
// fs.zipFiles, so that each chunk of a read does not get the file again.
func (fs *FS) getZipFileContents(mv store.ModuleVersion, mh store.ModHandle, path string) ([]byte, error) {
	k := pathContentsKey{mv, path}
	fs.zipArchivesMu.Lock()
	v, ok := fs.zipFiles.GetOk(k)
	fs.zipArchivesMu.Unlock()
	if ok {
		return v, nil
	}

	vi, err, _ := fs.sf.Do("zip-file:"+mv.Module+"@"+mv.Version+"/"+path, func() (any, error) {
		v, err := fs.Store.GetFile(context.Background(), mh, path)
		if err != nil {
			return nil, err
		}
		fs.zipArchivesMu.Lock()
		defer fs.zipArchivesMu.Unlock()
		if fs.zipFiles.EntrySize == nil {
			fs.zipFiles.EntrySize = func(_ pathContentsKey, v []byte) int64 { return int64(len(v)) }
			fs.zipFiles.MaxSize = zipFileCacheSize
		}
		fs.zipFiles.Set(k, v)
		return v, nil
	})
	if err != nil {
		return nil, err
	}
	return vi.([]byte), nil
}

// getMetaFileSize returns the size of the metadata file for the given
// extension. For "zip", it does not read file contents.
func (fs *FS) getMetaFileSize(ctx context.Context, mv store.ModuleVersion, ext string) (int64, error) {
	if ext == "zip" {
		archive, err := fs.getZipArchive(ctx, mv)
		if err != nil {
			return 0, err
		}
		return archive.Size(), nil
	}
	v, err := fs.getMetaFileByExt(ctx, mv, ext)
	return int64(len(v)), err
}

func (fs *FS) walkStoreModulePaths(ctx context.Context, mh store.ModHandle) iter.Seq[result.Of[string]] {
	return func(yield func(result.Of[string]) bool) {
		var doDir func(string) bool // recursive dir walker, called with "" (root) or "path/to/file-or-dir"
		doDir = func(path string) bool {
			if !yield(result.Value(path)) {
				return false
			}
			ents, err := fs.Store.Readdir(ctx, mh, path)
			if err != nil {
				yield(result.Error[string](err))
				return false
			}
			for _, ent := range ents {
				sub := ent.Name
				if path != "" {
					sub = path + "/" + ent.Name
				}
				if ent.Mode.IsDir() {
					if !doDir(sub) {
						return false
					}
				} else {
					if !yield(result.Value(sub)) {
						return false
					}
				}
			}
			return true
		}
		doDir("")
	}
}

// modVerHash is SHA256(store.ModuleVersion).
type modVerHash [sha256.Size]byte

func (h modVerHash) IsZero() bool { return h == modVerHash{} }

// pathHash is SHA256(either abs path or path-within-a-zip)
type pathHash [sha256.Size]byte

var (
	cdFileInfo    = mkWellKnownPathHash("info")
	cdFileMod     = mkWellKnownPathHash("mod")
	cdFileZiphash = mkWellKnownPathHash("ziphash")
	cdFileZip     = mkWellKnownPathHash("zip")
	pathHashTSGo  = mkWellKnownPathHash(wkTSGoExtracted)
)

func mkWellKnownPathHash(s string) pathHash {
	var h pathHash
	copy(h[:], s)
	return h
}

// returns (v, nil) on hit, (zero, nil) on miss, or (zero, err) on error.
func (fs *FS) moduleVersionWithHash(mvh modVerHash) (mv store.ModuleVersion, err error) {
	var zero store.ModuleVersion

	fs.mu.Lock()
	defer fs.mu.Unlock()
	if err := fs.initHandleMapsLocked(); err != nil {
		fs.logf("initHandleMapsLocked error: %v", err)
		return zero, err
	}
	return fs.modVerHash[mvh], nil
}

func (fs *FS) initHandleMapsLocked() error {
	if fs.modVerHash != nil {
		return nil
	}

	mvs, err := fs.Store.CachedModules(context.TODO())
	if err != nil {
		return fmt.Errorf("CachedModules: %w", err)
	}

	fs.modVerHash = make(map[modVerHash]store.ModuleVersion)
	fs.pathHashTarget = make(map[pathHash]handleTarget)
	fs.knownDirs = make(map[string]map[string]bool)

	for _, mv := range mvs {
		fs.modVerHash[hashModVersion(mv)] = mv
		fs.addModuleVersionPathsLocked(mv)
	}

	for _, path := range []string{
		"cache",
		"cache/download",
		statusFile,
	} {
		fs.addPathHashTargetLocked(path)
	}
	for _, goos := range tsGoGeese {
		for _, goarch := range tsGoGoarches {
			fs.addPathHashTargetLocked(fmt.Sprintf("tsgo-%s-%s", goos, goarch))
		}
	}

	return nil
}

// handleTargetWithPathHash maps from a NFS path hash
//
// should return [staleErr] on non-I/O-error-related miss.
func (fs *FS) handleTargetWithPathHash(ph pathHash) (handleTarget, error) {
	var zero handleTarget

	fs.mu.Lock()
	defer fs.mu.Unlock()

	if err := fs.initHandleMapsLocked(); err != nil {
		return zero, err
	}

	ht, ok := fs.pathHashTarget[ph]
	if !ok {
		return zero, staleErr(fmt.Errorf("unknown path hash %02x", ph))
	}
	return ht, nil
}

func (fs *FS) addModuleVersionPathsLocked(mv store.ModuleVersion) {
	// Make "cache/download/github.com/foo/bar/@v/v1.2.3.foo" and then walk up
	// its directories to add them to the cache. We don't care about the "foo"
	// final component; just the directories above it.
	fs.addParentPathsLocked(cdPath(mv, "foo"))

	// Now add the zip root directories above the one with the "@" in it.
	// e.g. "github.com/!azure/azure-sdk-for-go/sdk" components above
	// "github.com/!azure/azure-sdk-for-go/sdk/azcore@v1.11.0"
	path, err := modVerZipPrefix(mv)
	if err == nil {
		fs.addParentPathsLocked(path)
		if _, isTSGo := isTSGoModule(mv); !isTSGo {
			// Make the module's zip root directory show up in directory
			// listings of its parents, like a real GOMODCACHE that had
			// downloaded this module. The Tailscale Go toolchain is
			// excluded: it's not part of the GOMODCACHE layout, and
			// listing it would make tools that walk the module cache
			// (such as goimports) descend into an entire GOROOT.
			fs.addKnownDirLocked(path)
		}
	} else {
		fs.logf("failed to get modVerZipPrefix for %v: %v", mv, err)
	}
}

// addKnownDirLocked records that the directory dir (a slash-separated path
// such as "github.com/dblohm7/wingoes@v0.0.0-20260526185140-fb298caac7ca")
// exists, adding it and each of its parents to their parent's set of
// known subdirectories.
//
// fs.mu must be held and fs.knownDirs must be initialized.
func (fs *FS) addKnownDirLocked(dir string) {
	for dir != "" && dir != "." {
		parent := path.Dir(dir)
		if parent == "." {
			parent = ""
		}
		children, ok := fs.knownDirs[parent]
		if !ok {
			children = make(map[string]bool)
			fs.knownDirs[parent] = children
		}
		base := path.Base(dir)
		if children[base] {
			// If this directory is already known, so are all its parents.
			return
		}
		children[base] = true
		dir = parent
	}
}

// knownSubdirs returns the sorted names of the subdirectories known to exist
// within the directory dir, a slash-separated path relative to the filesystem
// root, where "" means the root itself.
//
// Only directories outside of any module's zip contents (such as "github.com"
// or "github.com/dblohm7") have known subdirectories, and only for module
// versions that are in the store or have been fetched by this process. A
// caller looking up a specific module version that's not listed can still
// find it; the listing is just what a real GOMODCACHE would show after
// downloading those modules.
func (fs *FS) knownSubdirs(dir string) []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if err := fs.initHandleMapsLocked(); err != nil {
		fs.logf("initHandleMapsLocked error: %v", err)
		return nil
	}
	return slices.Sorted(maps.Keys(fs.knownDirs[dir]))
}

func (fs *FS) addParentPathsLocked(s string) {
	for {
		s = path.Dir(s) // not filepath; we want forward slashes even on Windows
		switch s {
		case ".", "cache", "cache/download":
			// Stop once you see any of these.
			// They're all well-known already, so we're done.
			return
		}
		fs.addPathHashTargetLocked(s)
	}
}

func (fs *FS) addPathHashTargetLocked(path string) {
	fs.pathHashTarget[mkPathHash(path)] = handleTarget{
		path: path,
		segs: splitSegs(path),
	}
}

var procStart = time.Now()

// StatusJSON is the JSON type of the <root>/.gomodfs-status file and the debug
// HTTP handler's /status.json endpoint.
type StatusJSON struct {
	Filesystem string                   `json:"filesystem"`
	Uptime     float64                  `json:"uptime"` // seconds since process start
	Ops        map[string]*stats.OpStat `json:"ops,omitzero"`
}

// cdPath returns the "cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.foo" file.
// It returns an invalid path if mv is invalid or malformed.
func cdPath(mv store.ModuleVersion, ext string) string {
	escMod, _ := module.EscapePath(mv.Module)
	escVer, _ := module.EscapeVersion(mv.Version)
	return "cache/download/" + escMod + "/@v/" + escVer + "." + ext
}

func joinSegs(s []string) string {
	return strings.Join(s, "/")
}

func splitSegs(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "/")
}

func modVerZipPrefix(mv store.ModuleVersion) (string, error) {
	if trip, ok := isTSGoModule(mv); ok {
		return tsGoZipRoot(trip), nil
	}
	modEsc, err := module.EscapePath(mv.Module)
	if err != nil {
		return "", err
	}
	verEsc, err := module.EscapeVersion(mv.Version)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s@%s", modEsc, verEsc), nil
}

var infoTmpRx = regexp.MustCompile(`\.info\d+\.tmp$`)

func (s *FS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Stats.ServeHTTP(w, r)
}

// StatusJSON returns the JSON-encoded status
// of the <root>/.gomodfs-status file and the debug
// HTTP handler's /status.json endpoint.
func (f *FS) StatusJSON() []byte {
	stj, _ := json.MarshalIndent(StatusJSON{
		Filesystem: "gomodfs",
		Uptime:     time.Since(procStart).Seconds(),
		Ops:        f.Stats.Clone(),
	}, "", "  ")
	stj = append(stj, '\n')
	return stj
}

// MountOpts are options for mounting the gomodfs filesystem.
//
// A nil value is equivalent to the zero value.
type MountOpts struct {
	Debug bool // if true, enables debug logging

	// AllowOther, for FUSE mounts, is whether users other than the one
	// that mounted the filesystem may access it. Unless the mounting user
	// is root, it requires "user_allow_other" in /etc/fuse.conf.
	AllowOther bool
}

type MountRunner interface {
	Unmount() error
	Wait()
}

func (f *FS) MountWebDAV(mntPoint string, opt *MountOpts) (MountRunner, error) {
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("gomodfs: WebDAV mount is currently only supported on macOS")
	}
	if opt == nil {
		opt = &MountOpts{}
	}

	// Configure the WebDAV handler.
	ln, err := net.Listen("tcp", "localhost:8793")
	if err != nil {
		ln, err = net.Listen("tcp", "localhost:0")
	}
	if err != nil {
		return nil, fmt.Errorf("gomodfs: failed to listen on port: %w", err)
	}
	log.Printf("gomodfs: webdav listening %s", ln.Addr().String())
	hs := &http.Server{
		Handler: f.newWebDAVHandler(opt.Debug),
	}
	go hs.Serve(ln)

	out, err := exec.Command("/sbin/mount_webdav",
		"-S", // unmount without GUI popups on any problems
		"-v", "gomodfs",
		"http://localhost:"+strconv.Itoa(ln.Addr().(*net.TCPAddr).Port),
		mntPoint).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("gomodfs: failed to mount WebDAV: %w; output: %s", err, out)
	}
	log.Printf("gomodfs: mounted WebDAV at %s", mntPoint)

	mt := &webdavMount{ln: ln, path: mntPoint}
	mt.ctx, mt.cancel = context.WithCancel(context.Background())
	return mt, nil
}

func (fs *FS) MountNFS(mntDir string, nfsAddr net.Addr) error {
	port := nfsAddr.(*net.TCPAddr).Port
	ip, ok := netip.AddrFromSlice(nfsAddr.(*net.TCPAddr).IP)
	if !ok {
		return fmt.Errorf("gomodfs: invalid NFS address %q", nfsAddr)
	}
	if ip.IsUnspecified() || ip.IsLoopback() {
		ip = netip.MustParseAddr("127.0.0.1")
	}
	var mountBin, mountOpts string
	switch runtime.GOOS {
	case "darwin":
		mountBin = "/sbin/mount"
		mountOpts = darwinNFSMountOpts(port)
	case "linux":
		mountBin = "/usr/bin/mount"
		mountOpts = linuxNFSMountOpts(port)
	default:
		return fmt.Errorf("gomodfs: unsupported OS %q; NFS mount is currently only supported on linux and darwin", runtime.GOOS)
	}
	cmd := exec.Command(mountBin,
		"-t", "nfs",
		"-o", mountOpts,
		fmt.Sprintf("%s:/", ip),
		mntDir,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("gomodfs: failed to run mount command: %w; output: %s", err, out)
	}
	return nil
}

// https://linux.die.net/man/5/nfs
func linuxNFSMountOpts(nfsPort int) string {
	opts := []string{
		// port is port at which NFS service should be available
		// https://datatracker.ietf.org/doc/html/rfc1813#section-3.
		"port=" + fmt.Sprint(nfsPort),
		// mountport is port at which the mount RPC service should be available
		// https://datatracker.ietf.org/doc/html/rfc1813#section-5.2.
		"mountport=" + fmt.Sprint(nfsPort),
		// version is NFS version. go-nfs implements NFSv3.
		"vers=3",
		"tcp",
		"local_lock=all", // required to pacify cmd/go file locking
		// timeout for NFS operations in deciseconds.
		// 1800 = 3 minutes.
		"timeo=1800",
		// Create a readonly volume.
		"ro",
	}
	return strings.Join(opts, ",")
}

// https://linux.die.net/man/5/nfs
func darwinNFSMountOpts(nfsPort int) string {
	opts := []string{
		// port is port at which NFS service should be available
		// https://datatracker.ietf.org/doc/html/rfc1813#section-3.
		"port=" + fmt.Sprint(nfsPort),
		// mountport is port at which the mount RPC service should be available
		// https://datatracker.ietf.org/doc/html/rfc1813#section-5.2.
		"mountport=" + fmt.Sprint(nfsPort),
		// version is NFS version. go-nfs implements NFSv3.
		"vers=3",
		"tcp",
		"locallocks", // required to pacify cmd/go file locking
		// timeout for NFS operations in deciseconds.
		// 1800 = 3 minutes.
		"timeo=1800",
		// Create a readonly volume.
		"rdonly",
	}
	return strings.Join(opts, ",")
}

type webdavMount struct {
	path string
	ln   net.Listener

	cancel context.CancelFunc
	ctx    context.Context
}

func (mt *webdavMount) Unmount() error {
	mt.cancel()
	if err := mt.ln.Close(); err != nil {
		return fmt.Errorf("gomodfs: failed to close WebDAV listener: %w", err)
	}
	out, err := exec.Command("/sbin/umount", mt.path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("gomodfs: failed to unmount WebDAV: %w; %s", err, out)
	}
	return nil
}

func (mt *webdavMount) Wait() {
	<-mt.ctx.Done()
}
