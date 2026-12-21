// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !windows

package gomodfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/tailscale/gomodfs/internal/synthzip"
	"github.com/tailscale/gomodfs/store"
	"golang.org/x/mod/module"
)

func (f *FS) MountFUSE(mntPoint string, opt *MountOpts) (MountRunner, error) {
	root := &moduleNameNode{
		fs: f,
	}
	if opt == nil {
		opt = &MountOpts{}
	}

	// The tree is immutable, so let the kernel cache entries and
	// attributes for a long time. These are defaults for nodes that don't
	// set their own (such as the root and the directories above module
	// zip roots); go-fuse doesn't override nonzero per-node timeouts, such
	// as the status file's short one.
	//
	// Negative entries are cached for a long time too, which saves a
	// round trip for each of the many paths that cmd/go probes for and
	// that don't exist. That's safe because lookups return ENOENT only
	// for names that can never exist (see the tests in fuse_test.go).
	// Lookups that fail for reasons that might be transient, such as a
	// failure to fetch a module version, must return EIO instead, which
	// the kernel doesn't cache.
	longTimeout := 24 * time.Hour
	fsOpts := &fs.Options{
		EntryTimeout:    &longTimeout,
		AttrTimeout:     &longTimeout,
		NegativeTimeout: &longTimeout,
		MountOptions: fuse.MountOptions{
			Debug:         opt.Debug,
			AllowOther:    opt.AllowOther,
			FsName:        "gomodfs",
			DisableXAttrs: true,
			Options:       []string{"ro"},

			// As root, mount with mount(2) rather than the fusermount
			// helper, which minimal systems such as CI VM images may
			// not have. go-fuse falls back to fusermount if that fails.
			// Only Linux and FreeBSD support it; elsewhere it's ignored.
			DirectMount: os.Geteuid() == 0,
		},
	}

	var rawFS fuse.RawFileSystem = fs.NewNodeFS(root, fsOpts)
	if testHookWrapRawFS != nil {
		rawFS = testHookWrapRawFS(rawFS)
	}
	server, err := fuse.NewServer(rawFS, mntPoint, &fsOpts.MountOptions)
	if err != nil {
		return nil, err
	}
	go server.Serve()
	if err := server.WaitMount(); err != nil {
		return nil, err
	}
	return server, nil
}

// testHookWrapRawFS, if non-nil, wraps the FUSE filesystem that MountFUSE
// serves, so tests can observe the requests that reach gomodfs.
var testHookWrapRawFS func(fuse.RawFileSystem) fuse.RawFileSystem

type moduleNameNode struct {
	fs.Inode
	paths []string
	fs    *FS

	didInit bool
}

// Ensure that we implement NodeOnAdder
var _ = (fs.NodeOnAdder)((*moduleNameNode)(nil))

// OnAdd is called on mounting the file system. Use it to populate
// the file system tree.
func (s *moduleNameNode) OnAdd(ctx context.Context) {
	s.didInit = true
}

// Node types should implement some file system operations, eg. Lookup
var (
	_ = (fs.NodeLookuper)((*moduleNameNode)(nil))
	_ = (fs.NodeReaddirer)((*moduleNameNode)(nil))
)

// Readdir lists the directory's known contents.
//
// Directories outside of a module's zip contents are unbounded in principle
// (Lookup accepts any module path), so the listing contains only the module
// versions known so far (see [FS.knownSubdirs]), matching what a real
// GOMODCACHE would contain after downloading those modules. Tools such as
// goimports walk the module cache and would otherwise see an empty tree.
func (n *moduleNameNode) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	var ents []fuse.DirEntry
	if len(n.paths) == 0 {
		ents = append(ents,
			fuse.DirEntry{Name: "cache", Mode: fuse.S_IFDIR},
			fuse.DirEntry{Name: statusFile, Mode: fuse.S_IFREG},
		)
	}
	for _, name := range n.fs.knownSubdirs(strings.Join(n.paths, "/")) {
		ents = append(ents, fuse.DirEntry{Name: name, Mode: fuse.S_IFDIR})
	}
	return &dirStream{ents: ents}, 0
}

// cacheNegative, deferred by a Lookup that may have set out's timeouts
// with setLongTTL, clears them if the Lookup returns ENOENT, so that go-fuse
// replies with a negative entry that the kernel caches for the
// NegativeTimeout of fs.Options. Otherwise the kernel gets a bare ENOENT,
// which it doesn't cache.
func cacheNegative(out *fuse.EntryOut, errno *syscall.Errno) {
	if *errno == syscall.ENOENT {
		out.SetEntryTimeout(0)
		out.SetAttrTimeout(0)
	}
}

func setLongTTL(out *fuse.EntryOut) {
	out.AttrValid = 86400
	out.EntryValid = 86400
}

func (n *moduleNameNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (_ *fs.Inode, errno syscall.Errno) {
	defer cacheNegative(out, &errno)
	ctx = maybeIgnoreIgnoreContext(ctx)

	if strings.HasPrefix(name, ".") && !(len(n.paths) == 0 && name == statusFile) {
		// Dot files (.git, .DS_Store, etc) may exist inside a module's
		// zip, but never above one. See parsePath.
		return nil, syscall.ENOENT
	}

	setLongTTL(out)
	if len(n.paths) == 0 {
		if name == "cache" {
			return n.NewInode(ctx, &cacheRootNode{
				fs: n.fs,
			}, fs.StableAttr{
				Mode: fuse.S_IFDIR | 0755,
			}), 0
		}
		if name == statusFile {
			return n.NewInode(ctx, &statusFileNode{fs: n.fs},
				fs.StableAttr{Mode: fuse.S_IFREG | 0644}), 0
		}
		// As a special case for Tailscale's needs unrelated to the GOMODCACHE
		// layout (because I'm too lazy to write a separate FUSE filesystem
		// that's 95% identical and factor stuff out today), treat a directory
		// at the top level named "tsgo-$GOOS" as Tailscale's ~/.cache/tsgo/ directory
		// as expected by ./tool/go.
		if suf, ok := strings.CutPrefix(name, "tsgo-"); ok {
			goos, goarch, ok := strings.Cut(suf, "-")
			if !ok {
				log.Printf("Invalid tsgo name %q, expected tsgo-$GOOS-$GOARCH", name)
				return nil, syscall.ENOENT
			}
			if !validTSGoOSARCH(goos, goarch) {
				return nil, syscall.ENOENT
			}
			return n.NewInode(ctx, &tsgoRoot{
				fs:     n.fs,
				goos:   goos,
				goarch: goarch,
			}, fs.StableAttr{
				Mode: fuse.S_IFDIR | 0755,
			}), 0
		}

	}
	if strings.Contains(name, "@") {
		finalFrag, escVer, _ := strings.Cut(name, "@")
		var escName string
		if len(n.paths) > 0 {
			escName = strings.Join(n.paths, "/") + "/" + finalFrag
		} else {
			escName = finalFrag
		}
		mv, ok := parseModVersion(escName, escVer)
		if !ok {
			if n.fs.Verbose {
				log.Printf("Lookup of invalid module version %q@%q", escName, escVer)
			}
			return nil, syscall.ENOENT
		}
		root, err := n.fs.getZipRoot(ctx, mv)
		if err != nil {
			log.Printf("Failed to get ziproot handle for %v: %v", mv, err)
			return nil, syscall.EIO
		}
		return n.NewInode(ctx, &pathUnderZipRoot{
			fs:   n.fs,
			mv:   mv,
			root: root,
			mode: os.ModeDir,
		}, fs.StableAttr{
			Mode: fuse.S_IFDIR | 0755,
		}), 0
	}
	in := n.Inode.NewInode(ctx, &moduleNameNode{
		fs:    n.fs,
		paths: append(slices.Clone(n.paths), name),
	}, fs.StableAttr{
		Mode: fuse.S_IFDIR | 0755,
	})
	return in, 0
}

// pathUnderZipRoot is some file or directory under a module's zip root.
type pathUnderZipRoot struct {
	fs.Inode
	fs   *FS
	mv   store.ModuleVersion // module version for this directory
	root store.ModHandle
	mode os.FileMode // either fs.ModeDir or regular file mode bits, either 0644 or 0755
	size int64       // for regular files; -1 if unknown (will require extra fetches)
	path string      // empty for root, else "dir" or "dir/subdir"; no trailing slash

	mu   sync.Mutex
	ents []*store.Dirent
	ent  map[string]*store.Dirent // non-nil once ents is initialized
}

var (
	_ = (fs.NodeLookuper)((*pathUnderZipRoot)(nil))
	_ = (fs.NodeReaddirer)((*pathUnderZipRoot)(nil))
	_ = (fs.NodeReader)((*pathUnderZipRoot)(nil))
	_ = (fs.NodeGetattrer)((*pathUnderZipRoot)(nil))
	_ = (fs.NodeOpener)((*pathUnderZipRoot)(nil))
)

func (n *pathUnderZipRoot) initDirEntsLocked(ctx context.Context) error {
	if n.ent != nil {
		return nil
	}
	span := n.fs.Stats.StartSpan("Store.Readdir")
	ents, err := n.fs.Store.Readdir(ctx, n.root, n.path)
	span.End(err)
	if err != nil {
		return fmt.Errorf("failed to get dir files for %q: %w", n.path, err)
	}
	n.ent = make(map[string]*store.Dirent)
	for _, e := range ents {
		n.ent[e.Name] = &e
		n.ents = append(n.ents, &e)
	}
	return nil
}

func (n *pathUnderZipRoot) Getattr(ctx context.Context, h fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	defer n.fs.Stats.StartSpan("pathUnderZipRoot-Getattr").End(nil)
	out.AttrValid = 86400 * 90 // valid for 90 days
	out.Size = uint64(n.size)
	out.Mode = fuseMode(n.mode)
	return 0
}

func (n *pathUnderZipRoot) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (_ *fs.Inode, errno syscall.Errno) {
	ctx = maybeIgnoreIgnoreContext(ctx)

	if !n.mode.IsDir() {
		log.Printf("Lookup called on non-directory %q", n.path)
		return nil, syscall.ENOTDIR
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	if err := n.initDirEntsLocked(ctx); err != nil {
		if n.fs.Verbose {
			log.Printf("Lookup(%v, %q, %q): %v", n.mv, n.path, name, err)
		}
		return nil, syscall.EIO
	}
	ent, ok := n.ent[name]
	if !ok {
		// Leave out's timeouts unset so go-fuse turns this ENOENT into
		// a negative entry that the kernel caches for NegativeTimeout.
		return nil, syscall.ENOENT
	}
	setLongTTL(out)
	out.Size = uint64(ent.Size)
	out.Mode = fuseMode(ent.Mode)

	// Return the existing child, if any, so the kernel sees the same node
	// ID it already has. A new inode (as from a READDIRPLUS, which looks
	// up every entry) would make the kernel drop its cached inode, and
	// with it the file's page cache.
	if ch := n.GetChild(name); ch != nil {
		return ch, 0
	}

	path := name
	if n.path != "" {
		path = n.path + "/" + name
	}
	out.Size = uint64(ent.Size)
	out.Mode = fuseMode(ent.Mode)
	return n.NewInode(ctx, &pathUnderZipRoot{
		fs:   n.fs,
		mv:   n.mv,
		root: n.root,
		path: path,
		mode: ent.Mode,
		size: ent.Size,
	}, fs.StableAttr{Mode: fuseMode(ent.Mode)}), 0
}

// fuseMode maps the limited subset of os.FileMode values that
// Go module zip files use to FUSE file modes.
// It's also approximately what git uses.
// (Git can do symlinks, but Go module zip files don't.)
func fuseMode(m os.FileMode) uint32 {
	if m.IsDir() {
		return fuse.S_IFDIR | 0755
	}
	if m&0o111 != 0 {
		return fuse.S_IFREG | 0755 // executable file
	}
	return fuse.S_IFREG | 0644
}

// OpendirHandle opens a directory, letting the kernel cache its listing.
func (n *pathUnderZipRoot) OpendirHandle(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	ds, errno := n.Readdir(ctx)
	if errno != 0 {
		return nil, 0, errno
	}
	return &dirHandle{ents: ds.(*dirStream).ents}, fuse.FOPEN_CACHE_DIR | fuse.FOPEN_KEEP_CACHE, 0
}

// dirHandle is an open directory listing.
type dirHandle struct {
	mu   sync.Mutex
	ents []fuse.DirEntry
	i    int
}

func (h *dirHandle) Readdirent(context.Context) (*fuse.DirEntry, syscall.Errno) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.i >= len(h.ents) {
		return nil, 0
	}
	e := h.ents[h.i]
	h.i++
	e.Off = uint64(h.i)
	return &e, 0
}

func (h *dirHandle) Seekdir(_ context.Context, off uint64) syscall.Errno {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.i = int(off)
	return 0
}

func (n *pathUnderZipRoot) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	ctx = maybeIgnoreIgnoreContext(ctx)

	n.mu.Lock()
	defer n.mu.Unlock()

	if err := n.initDirEntsLocked(ctx); err != nil {
		log.Printf("Readdir(%v, %q) initDirEnts error: %v", n.mv, n.path, err)
		return nil, syscall.EIO
	}

	ents := make([]fuse.DirEntry, len(n.ents))
	for i, ge := range n.ents {
		ents[i] = fuse.DirEntry{
			Name: ge.Name,
			Mode: fuseMode(ge.Mode),
			Off:  uint64(i),
		}
	}
	return &dirStream{ents: ents}, 0
}

// isReadonlyOpenFlags reports whether flags, from a FUSE open request, open
// a file for reading only. Other flags are allowed, such as O_LARGEFILE, or
// the kernel's FMODE_EXEC (0x20) when it opens a file to execute it.
func isReadonlyOpenFlags(flags uint32) bool {
	return flags&syscall.O_ACCMODE == syscall.O_RDONLY &&
		flags&(syscall.O_TRUNC|syscall.O_APPEND|syscall.O_CREAT) == 0
}

func (n *pathUnderZipRoot) Open(_ context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if n.mode.IsDir() {
		if n.fs.Verbose {
			log.Printf("Open called on directory %q", n.path)
		}
		return nil, 0, syscall.EISDIR
	}
	if !isReadonlyOpenFlags(flags) {
		log.Printf("non-readonly open(%v %q) with flags %x", n.mv, n.path, flags)
		return nil, 0, syscall.EINVAL
	}
	return nil, fuse.FOPEN_KEEP_CACHE, 0
}

// useGoFUSECtx, if true, makes gomodfs ignore the contexts
// passed from go-fuse and instead just always uses context.Background().
var useGoFUSECtx = os.Getenv("USE_GO_FUSE_CONTEXT") == "1"

func maybeIgnoreIgnoreContext(ctx context.Context) context.Context {
	if useGoFUSECtx {
		return ctx
	}
	return context.Background()
}

func (n *pathUnderZipRoot) Read(ctx context.Context, h fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	ctx = maybeIgnoreIgnoreContext(ctx)

	if n.mode.IsDir() {
		if n.fs.Verbose {
			log.Printf("Read called on directory %q", n.path)
		}
		return nil, syscall.EISDIR
	}

	span := n.fs.Stats.StartSpan("pathUnderZipRoot-Read")

	// Read through the FS's bounded file contents cache rather than
	// keeping a copy per inode, which would hold memory until the kernel
	// forgets the inode, without regard to FileCacheSize. The kernel's
	// page cache (see FOPEN_KEEP_CACHE in Open) serves most repeat reads
	// without calling Read at all.
	contents, err := n.fs.GetFileContents(ctx, n.mv, n.root, n.path)
	span.End(err)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("GetFileContents(%v, %q) failed: %v", n.mv, n.path, err)
		}
		return nil, syscall.EIO
	}
	return readAtBytes(contents, dest, off), 0
}

// readAtBytes returns the read result for reading up to len(dest) bytes
// of b at offset off. Reads at or past the end of b return no data.
func readAtBytes(b, dest []byte, off int64) fuse.ReadResult {
	if off < 0 || off >= int64(len(b)) {
		return fuse.ReadResultData(nil)
	}
	end := min(off+int64(len(dest)), int64(len(b)))
	return fuse.ReadResultData(b[off:end])
}

type memFile struct {
	fs.Inode
	contents []byte
	mode     uint32
}

var (
	_ = (fs.NodeOpener)((*memFile)(nil))
	_ = (fs.NodeReader)((*memFile)(nil))
	_ = (fs.NodeGetattrer)((*memFile)(nil))
)

func (f *memFile) Read(_ context.Context, h fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	return readAtBytes(f.contents, dest, off), 0
}

func (f *memFile) Open(_ context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if !isReadonlyOpenFlags(flags) {
		log.Printf("non-readonly open with flags %x", flags)
		return nil, 0, syscall.EINVAL
	}
	return nil, fuse.FOPEN_KEEP_CACHE, 0
}

func (f *memFile) Getattr(_ context.Context, h fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.AttrValid = 86400 * 90 // valid forever; 90 days will do
	out.Mode = fuse.S_IFREG | (f.mode & 0o777)
	out.Size = uint64(len(f.contents))
	return 0
}

// zipFile is a synthetic module .zip file. It reads file contents only
// when a read needs them.
type zipFile struct {
	fs.Inode
	fs   *FS
	mv   store.ModuleVersion
	size int64
}

var (
	_ = (fs.NodeOpener)((*zipFile)(nil))
	_ = (fs.NodeReader)((*zipFile)(nil))
	_ = (fs.NodeGetattrer)((*zipFile)(nil))
)

func (f *zipFile) Read(ctx context.Context, h fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	ctx = maybeIgnoreIgnoreContext(ctx)
	archive, err := f.fs.getZipArchive(ctx, f.mv)
	if err != nil {
		log.Printf("Failed to get zip archive for %v: %v", f.mv, err)
		return nil, syscall.EIO
	}
	n, err := archive.ReadAt(dest, off)
	if err != nil && err != io.EOF {
		log.Printf("zip ReadAt: %v", err)
		return nil, syscall.EIO
	}
	return fuse.ReadResultData(dest[:n]), 0
}

func (f *zipFile) Open(_ context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if !isReadonlyOpenFlags(flags) {
		log.Printf("non-readonly open with flags %x", flags)
		return nil, 0, syscall.EINVAL
	}
	return nil, fuse.FOPEN_KEEP_CACHE, 0
}

func (f *zipFile) Getattr(_ context.Context, h fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.AttrValid = 86400 * 90 // valid forever; 90 days will do
	out.Mode = fuse.S_IFREG | 0644
	out.Size = uint64(f.size)
	return 0
}

type symLink struct {
	fs.Inode
	contents []byte // contents of symlink
	mode     uint32
}

var _ = (fs.NodeGetattrer)((*symLink)(nil))
var _ = (fs.NodeReadlinker)((*symLink)(nil))

func (f *symLink) Getattr(_ context.Context, h fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.AttrValid = 86400 * 90 // valid forever; 90 days will do
	out.Mode = fuse.S_IFLNK | (f.mode & 0o777)
	return 0
}

func (f *symLink) Readlink(_ context.Context) ([]byte, syscall.Errno) {
	return f.contents, 0
}

type dirStream struct {
	ents []fuse.DirEntry
}

func (s *dirStream) HasNext() bool { return len(s.ents) > 0 }
func (s *dirStream) Close()        {}
func (s *dirStream) Next() (fuse.DirEntry, syscall.Errno) {
	ent := s.ents[0]
	s.ents = s.ents[1:]
	return ent, 0
}

// cacheRootNode is the $GOMODCACHE/cache directory, containing
// just a "download" directory within it.
type cacheRootNode struct {
	fs.Inode
	fs *FS
}

var (
	_ fs.NodeLookuper = (*cacheRootNode)(nil)
)

func (n *cacheRootNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (_ *fs.Inode, errno syscall.Errno) {
	defer cacheNegative(out, &errno)
	ctx = maybeIgnoreIgnoreContext(ctx)

	setLongTTL(out)
	if name != "download" {
		log.Printf("Lookup(%q) in cache root, but only 'download' is allowed", name)
		return nil, syscall.ENOENT
	}
	in := n.NewInode(ctx, &cacheDownloadNode{
		fs:   n.fs,
		segs: nil, // root
	}, fs.StableAttr{
		Mode: fuse.S_IFDIR | 0755,
	})
	return in, 0
}

// cacheDownloadNode is a path-segment-building node at or under the
// $GOMODCACHE/cache/download directory, containing the downloaded modules. It
// ends when it finds a "/@v/" segment, in which case its module field is set.
type cacheDownloadNode struct {
	fs.Inode
	fs *FS

	segs   []string // path segments, e.g. ["!microsoft", "go-winio"] (empty if module is set)
	module string   // if non-empty, the module name unescaped, e.g. "Microsoft.com/go-winio" (in the /@v/ directory)
}

var (
	_ fs.NodeLookuper = (*cacheDownloadNode)(nil)
)

func (n *cacheDownloadNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (_ *fs.Inode, errno syscall.Errno) {
	defer cacheNegative(out, &errno)
	ctx = maybeIgnoreIgnoreContext(ctx)
	setLongTTL(out)

	if n.module != "" {
		return n.lookupUnderModule(ctx, name, out)
	}

	if strings.HasPrefix(name, ".") {
		// Dot files never exist under cache/download. See parsePath.
		return nil, syscall.ENOENT
	}

	if name == "@v" {
		unescaped, err := module.UnescapePath(strings.Join(n.segs, "/"))
		if err != nil {
			return nil, syscall.ENOENT
		}
		in := n.NewInode(ctx, &cacheDownloadNode{
			fs:     n.fs,
			module: unescaped,
		}, fs.StableAttr{
			Mode: fuse.S_IFDIR | 0755,
		})
		return in, 0
	}

	in := n.NewInode(ctx, &cacheDownloadNode{
		fs:   n.fs,
		segs: append(n.segs[:len(n.segs):len(n.segs)], name),
	}, fs.StableAttr{
		Mode: fuse.S_IFDIR | 0755,
	})
	return in, 0
}

// lookupUnderModule is Lookup for a cacheDownloadNode that's hit the /@v/
// directory, meaning it has a module name set.
func (n *cacheDownloadNode) lookupUnderModule(ctx context.Context, name string, out *fuse.EntryOut) (_ *fs.Inode, retErrNo syscall.Errno) {
	ctx = maybeIgnoreIgnoreContext(ctx)

	// We are in the /@v/ directory, so we should return a file. e.g. one of these:
	// /tmp/dl/cache/download/github.com/!microsoft/go-winio/@v/v0.6.2.info
	// /tmp/dl/cache/download/github.com/!microsoft/go-winio/@v/v0.6.2.mod
	// /tmp/dl/cache/download/github.com/!microsoft/go-winio/@v/v0.6.2.ziphash

	if strings.HasSuffix(name, ".partial") {
		return nil, syscall.ENOENT
	}

	dotExt := filepath.Ext(name)
	switch dotExt {
	case ".info", ".mod", ".ziphash", ".zip":
		ext := dotExt[1:] // "info", "mod", "ziphash", "zip"

		sp := n.fs.Stats.StartSpan("get-metafile-" + ext)
		defer func() {
			if retErrNo != 0 {
				sp.End(retErrNo)
			} else {
				sp.End(nil)
			}
		}()

		escVer := strings.TrimSuffix(name, dotExt) // "v0.0.0-20240501181205-ae6ca9944745"
		version, err := module.UnescapeVersion(escVer)
		if err != nil {
			return nil, syscall.ENOENT
		}
		mv := store.ModuleVersion{
			Module:  n.module,
			Version: version,
		}

		if ext == "zip" {
			archive, err := n.fs.getZipArchive(ctx, mv)
			if err != nil {
				log.Printf("Failed to get zip archive for %v: %v", mv, err)
				if errors.Is(err, synthzip.ErrTooLarge) {
					return nil, syscall.ENOENT // see getZipArchive
				}
				return nil, syscall.EIO
			}
			out.Size = uint64(archive.Size())
			in := n.NewInode(ctx, &zipFile{
				fs:   n.fs,
				mv:   mv,
				size: archive.Size(),
			}, fs.StableAttr{
				Mode: fuse.S_IFREG | 0644,
			})
			return in, 0
		}

		v, err := n.fs.getMetaFileByExt(ctx, mv, ext)
		if err != nil {
			log.Printf("Failed to get %s file for %v: %v", ext, mv, err)
			return nil, syscall.EIO
		}
		out.Size = uint64(len(v))
		in := n.NewInode(ctx, &memFile{
			contents: v,
			mode:     0644,
		}, fs.StableAttr{
			Mode: fuse.S_IFREG | 0644,
		})
		return in, 0
	}

	if infoTmpRx.MatchString(name) {
		// Ignore .infoNNN.tmp files. This is cmd/go trying to remove a field
		// from an info file on disk even though the field doesn't exist; it's
		// just getting confused because the serialized JSON doesn't match
		// byte-for-byte because some fields were reordered at some point and
		// modules older than a certain date have *.info files cached on
		// proxy.golang.org in different orders and this confused Go's best
		// effort field cleaning code. But it's fine if the write fails (e.g. on
		// a read-only filesystem) so we just correctly say it doesn't exist
		// here and deny the create later by not implementing Create, so the
		// default is EROFS (read-only filesystem).
		return nil, syscall.ENOENT
	}

	// Anything else (such as the "list" file, or lock files) doesn't
	// exist. See parsePath.
	if n.fs.Verbose {
		log.Printf("Lookup(%q) in %q/@v: not found", name, n.module)
	}
	return nil, syscall.ENOENT
}

type statusFileNode struct {
	fs.Inode
	fs *FS
}

func (n *statusFileNode) Open(_ context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	return &statusFH{json: n.fs.StatusJSON()}, fuse.FOPEN_DIRECT_IO, 0
}

type statusFH struct {
	json []byte
}

func (f *statusFileNode) Read(_ context.Context, h fs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	fh, ok := h.(*statusFH)
	if !ok {
		log.Printf("statusFile.Getattr called with non-statusFH handle %T", h)
		return fuse.ReadResultData(nil), syscall.EIO
	}
	return readAtBytes(fh.json, dest, off), 0
}

func (f *statusFileNode) Getattr(_ context.Context, h fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	fh, ok := h.(*statusFH)

	out.AttrValid = 1
	out.Mode = fuse.S_IFREG | 0644
	if !ok {
		out.Size = 123 // just a placeholder; we don't know the size yet
	} else {
		out.Size = uint64(len(fh.json))
	}
	return 0
}

// tsGoRoot is Tailscale's ~/.cache/tsgo directory.
// It pretends to the GOOS as given by the "goos" and "goarch" fields.
//
// It can contain two types of entries:
//  1. ${git-hash}.extracted file containing the git hash and a newline
//  2. ${git-hash}/ directory of contents
//
// Where git-hash is the hash of a github.com/tailscale/go
// commit which becomes its release filename like
// https://github.com/tailscale/go/releases/download/build-1cd3bf1a6eaf559aa8c00e749289559c884cef09/linux-amd64.tar.gz
// which is downloaded and git-tree-ified to back
// the directory in (2) above.
type tsgoRoot struct {
	fs.Inode
	fs *FS

	goos   string // "linux", "darwin", etc.
	goarch string // "amd64", "arm64", etc.
}

var _ = (fs.NodeLookuper)((*tsgoRoot)(nil))

var tsgoRootLookupRx = regexp.MustCompile(`^([a-f0-9]{40})(\.extracted)?$`)

func (n *tsgoRoot) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (_ *fs.Inode, errno syscall.Errno) {
	defer cacheNegative(out, &errno)
	ctx = maybeIgnoreIgnoreContext(ctx)

	m := tsgoRootLookupRx.FindStringSubmatch(name)
	if m == nil {
		return nil, syscall.ENOENT
	}

	hash, wantExtractedFile := m[1], m[2] != ""

	mv, root, err := n.fs.getTailscaleGoRoot(ctx, n.goos, n.goarch, hash)
	if err != nil {
		log.Printf("Failed to get tailscale go root for %s/%s/%s: %v", n.goos, n.goarch, hash, err)
		return nil, syscall.EIO
	}

	setLongTTL(out)

	if wantExtractedFile {
		contents := tsgoExtractedFileContents(hash)
		out.Size = uint64(len(contents))
		in := n.NewInode(ctx, &memFile{
			contents: contents,
			mode:     0644,
		}, fs.StableAttr{
			Mode: fuse.S_IFREG | 0644,
		})
		return in, 0
	}

	return n.NewInode(ctx, &pathUnderZipRoot{
		fs:   n.fs,
		mv:   mv,
		root: root,
		mode: os.ModeDir,
	}, fs.StableAttr{
		Mode: fuse.S_IFDIR | 0755,
	}), 0
}
