// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// no FUSE support on Windows

//go:build !windows

package gomodfs

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/tailscale/gomodfs/store"
	"github.com/tailscale/gomodfs/store/gitstore"
)

var debugFUSE = flag.Bool("debug-fuse", false, "verbose FUSE debugging")

// runFUSETests is whether to run the tests that mount FUSE filesystems. They
// only run by default on Linux: on macOS, mounting needs macFUSE, which
// GitHub's runners don't have and which can prompt on developer machines.
var runFUSETests = flag.Bool("run-fuse-tests", runtime.GOOS == "linux" || os.Getenv("RUN_FUSE_TESTS") == "1", "whether to run the FUSE tests; the default is true on Linux or with RUN_FUSE_TESTS=1")

// skipUnlessFUSETests skips t unless runFUSETests is set.
func skipUnlessFUSETests(t *testing.T) {
	t.Helper()
	if !*runFUSETests {
		t.Skip("skipping FUSE test; set --run-fuse-tests or RUN_FUSE_TESTS=1 to run it")
	}
}

var hitNetwork = flag.Bool("run-network-tests", os.Getenv("CI") == "true", "run network tests")

func TestFilesystem(t *testing.T) {
	if !*hitNetwork {
		t.Skip("Skipping network tests; set --run-network-tests to run them")
	}

	type testEnv struct {
		*testing.T
		mnt string
	}

	type checker func(t testEnv) error
	pathContents := func(path, want string) checker {
		return func(t testEnv) error {
			got, err := os.ReadFile(filepath.Join(t.mnt, path))
			if err != nil {
				return err
			}
			if string(got) != want {
				return fmt.Errorf("unexpected content for %q: got %q, want %q", path, got, want)
			}
			return nil
		}
	}
	fileSize := func(path string, wantSize int64) checker {
		return func(t testEnv) error {
			fi, err := os.Stat(filepath.Join(t.mnt, path))
			if err != nil {
				return err
			}
			if fi.IsDir() {
				return fmt.Errorf("expected file %q to be a regular file, but it is a directory", path)
			}
			if fi.Size() != wantSize {
				return fmt.Errorf("unexpected size for %q: got %d, want %d", path, fi.Size(), wantSize)
			}
			return nil
		}
	}

	dirContains := func(dir string, wantNames ...string) checker {
		return func(t testEnv) error {
			ents, err := os.ReadDir(filepath.Join(t.mnt, dir))
			if err != nil {
				return err
			}
			var got []string
			for _, ent := range ents {
				got = append(got, ent.Name())
			}
			for _, want := range wantNames {
				if !slices.Contains(got, want) {
					return fmt.Errorf("directory %q is missing entry %q; got %v", dir, want, got)
				}
			}
			return nil
		}
	}

	tests := []struct {
		name   string
		checks []checker
	}{
		{
			name: "hit-cache-dir-first",
			checks: []checker{
				pathContents(
					"cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.mod",
					"module go4.org/mem\n\ngo 1.14\n",
				),
				fileSize(
					"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745/mem.go",
					12195,
				),
			},
		},
		{
			name: "hit-file-dir-first",
			checks: []checker{
				fileSize(
					"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745/mem.go",
					12195,
				),
				pathContents(
					"cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.mod",
					"module go4.org/mem\n\ngo 1.14\n",
				),
			},
		},
		{
			// Tools such as goimports walk the GOMODCACHE tree looking for
			// packages, so directories above a module's zip root must list
			// the modules known so far.
			name: "readdir-lists-known-modules",
			checks: []checker{
				dirContains("", "cache"),
				fileSize(
					"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745/mem.go",
					12195,
				),
				dirContains("", "cache", "go4.org"),
				dirContains("go4.org", "mem@v0.0.0-20240501181205-ae6ca9944745"),
			},
		},
		{
			name: "module-without-slash",
			checks: []checker{
				fileSize(
					"gocloud.dev@v0.20.0/blob/fileblob/example_test.go",
					2137,
				),
			},
		},
		{
			// This test is a regression test for a bug where this repo contains
			// a tree with a "testing" directory and "testing.md" file. Per
			// normal sorting rules, "testing" should come first in the tree
			// object, but git has an undocumented rule that tree entries
			// pointing to trees have an implicit final "/" at the end of their
			// name before sorting happens. Without that, git fsck will fail
			// and git index-pack --strict won't accept the pack file.
			name: "tree-not-sorted-error",
			checks: []checker{
				fileSize(
					"cache/download/google.golang.org/api/@v/v0.57.0.mod",
					661,
				),
			},
		},
		{
			name: "file-with-spaces", // whoops
			checks: []checker{
				fileSize(
					"github.com/docker/cli@v25.0.0+incompatible/cli/command/image/testdata/remove-command-success.Image Deleted and Untagged.golden",
					33,
				),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			goModCacheDir := t.TempDir()
			t.Logf("mount: %v", goModCacheDir)
			gitDir := t.TempDir()

			cmd := exec.Command("git", "init", gitDir)
			cmd.Dir = gitDir
			if err := cmd.Run(); err != nil {
				t.Fatalf("Failed to init git repo: %v", err)
			}

			store := &gitstore.Storage{GitRepo: gitDir}
			mfs := &FS{
				Store:   store,
				Verbose: true,
			}

			skipUnlessFUSETests(t)
			root := &moduleNameNode{
				fs: mfs,
			}
			server, err := fs.Mount(goModCacheDir, root, &fs.Options{
				MountOptions: fuse.MountOptions{Debug: *debugFUSE},
			})
			if err != nil {
				if runtime.GOOS == "darwin" && os.Getenv("CI") == "true" {
					t.Skipf("Mount failed on GitHub macOS runners (no FUSE kernel module); skipping test. Got error: %v", err)
				}
				t.Fatalf("Mount: %v", err)
			}
			defer func() {
				err := server.Unmount()
				if err != nil {
					t.Errorf("Unmount error: %v", err)
				}
				if t.Failed() {
					t.Logf("Sleeping for 5m... to allow inspection of %s", goModCacheDir)
					time.Sleep(5 * time.Minute)
				}
			}()
			didWait := make(chan struct{})
			go func() {
				defer close(didWait)
				server.Wait()
			}()

			for i, check := range tt.checks {
				env := testEnv{
					T:   t,
					mnt: goModCacheDir,
					// TODO: stats on HTTP faults
				}
				if err := check(env); err != nil {
					t.Errorf("check[%d]: %v", i, err)
				}
			}
		})
	}
}

// mountTestFUSE mounts mfs with FUSE in a new temporary directory, which it
// returns. It unmounts at the end of the test. It skips the test if FUSE
// isn't available.
func mountTestFUSE(t *testing.T, mfs *FS) string {
	t.Helper()
	skipUnlessFUSETests(t)
	if _, err := os.Stat("/dev/fuse"); err != nil && runtime.GOOS == "linux" {
		t.Skipf("no FUSE: %v", err)
	}
	mnt := t.TempDir()
	mr, err := mfs.MountFUSE(mnt, &MountOpts{Debug: *debugFUSE})
	if err != nil {
		if runtime.GOOS != "linux" {
			t.Skipf("FUSE mount failed: %v", err)
		}
		t.Fatalf("MountFUSE: %v", err)
	}
	t.Cleanup(func() {
		if err := mr.Unmount(); err != nil {
			t.Errorf("Unmount: %v", err)
		}
	})
	return mnt
}

// newOfflineTestFS returns an FS backed by a new git store that downloads
// modules from testdata, using testDataTransport.
func newOfflineTestFS(t *testing.T) *FS {
	t.Helper()
	st := &gitstore.Storage{GitRepo: testGitDir(t)}
	addStopGitStoreCleanup(t, st)
	return &FS{
		Store:  st,
		Client: &http.Client{Transport: testDataTransport{}},
		Logf:   t.Logf,
	}
}

func TestIsReadonlyOpenFlags(t *testing.T) {
	const (
		oLargefile = 0x8000 // O_LARGEFILE on Linux amd64, in FUSE open requests
		fmodeExec  = 0x20   // the kernel's FMODE_EXEC, when it opens a file to exec
	)
	tests := []struct {
		name  string
		flags uint32
		want  bool
	}{
		{"rdonly", syscall.O_RDONLY, true},
		{"largefile", oLargefile, true},
		{"exec", oLargefile | fmodeExec, true},
		{"nonblock", syscall.O_NONBLOCK, true},
		{"wronly", syscall.O_WRONLY, false},
		{"rdwr", syscall.O_RDWR, false},
		{"trunc", syscall.O_TRUNC, false},
		{"append", syscall.O_APPEND, false},
		{"creat", syscall.O_CREAT, false},
	}
	for _, tt := range tests {
		if got := isReadonlyOpenFlags(tt.flags); got != tt.want {
			t.Errorf("%s: isReadonlyOpenFlags(%#x) = %v; want %v", tt.name, tt.flags, got, tt.want)
		}
	}
}

// TestFUSENotExist tests lookups that return ENOENT. Each must be of a name
// that can never exist, since the kernel caches ENOENT results (see
// NegativeTimeout in MountFUSE).
func TestFUSENotExist(t *testing.T) {
	mnt := mountTestFUSE(t, newOfflineTestFS(t))

	const mem = "go4.org/mem@v0.0.0-20240501181205-ae6ca9944745"
	const memDL = "cache/download/go4.org/mem/@v/"
	if _, err := os.Stat(filepath.Join(mnt, mem, "mem.go")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(mnt, memDL, "v0.0.0-20240501181205-ae6ca9944745.mod")); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{
		".git",
		"go4.org/.DS_Store",
		"github.com/Upper@v1.0.0", // unescaped uppercase is invalid
		"github.com/foo@v1.0.0-!", // invalid version escape
		mem + "/no-such-file.go",
		"cache/.lock",
		"cache/download/.DS_Store",
		"cache/download/github.com/Upper/@v/v1.0.0.mod",
		memDL + "list",
		memDL + "v0.0.0-20240501181205-ae6ca9944745.lock",
		memDL + "v0.0.0-20240501181205-ae6ca9944745.zip.partial",
		memDL + "v0.0.0-!.mod", // invalid version escape
	} {
		_, err := os.Stat(filepath.Join(mnt, name))
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Stat(%q) = %v; want ENOENT", name, err)
		}
	}
}

func TestReadAtBytes(t *testing.T) {
	b := []byte("hello")
	tests := []struct {
		off  int64
		n    int
		want string
	}{
		{0, 5, "hello"},
		{0, 10, "hello"},
		{1, 2, "el"},
		{4, 10, "o"},
		{5, 10, ""},
		{6, 10, ""},
		{1 << 62, 10, ""},
		{-1, 10, ""},
	}
	for _, tt := range tests {
		res := readAtBytes(b, make([]byte, tt.n), tt.off)
		got, st := res.Bytes(nil)
		if st != fuse.OK {
			t.Fatalf("Bytes status = %v", st)
		}
		if string(got) != tt.want {
			t.Errorf("readAtBytes(off=%d, n=%d) = %q; want %q", tt.off, tt.n, got, tt.want)
		}
	}
}

// TestFUSEReadUsesFileCache tests that FUSE reads go through the FS's
// file contents cache, which is bounded by FileCacheSize, rather than
// each inode keeping its own copy.
func TestFUSEReadUsesFileCache(t *testing.T) {
	mfs := newOfflineTestFS(t)
	cs := &getFileCountingStore{Store: mfs.Store}
	mfs.Store = cs
	mnt := mountTestFUSE(t, mfs)

	const mem = "go4.org/mem@v0.0.0-20240501181205-ae6ca9944745"
	got, err := os.ReadFile(filepath.Join(mnt, mem, "fold.go"))
	if err != nil {
		t.Fatal(err)
	}
	if n := cs.getFiles.Load(); n != 1 {
		t.Errorf("store GetFile calls after FUSE read = %d; want 1", n)
	}

	mv := store.ModuleVersion{Module: "go4.org/mem", Version: "v0.0.0-20240501181205-ae6ca9944745"}
	mh, err := mfs.getZipRoot(t.Context(), mv)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := mfs.GetFileContents(t.Context(), mv, mh, "fold.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(cached, got) {
		t.Errorf("GetFileContents and FUSE read differ")
	}
	if n := cs.getFiles.Load(); n != 1 {
		t.Errorf("store GetFile calls after GetFileContents = %d; want 1 (cache hit)", n)
	}
}

// failingTransport is an http.RoundTripper that fails all requests while
// down is set and otherwise uses testDataTransport.
type failingTransport struct {
	down atomic.Bool
}

func (t *failingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.down.Load() {
		return nil, errors.New("network is down")
	}
	return testDataTransport{}.RoundTrip(r)
}

// TestFUSEFailedLookupNotCached tests that the kernel doesn't cache a
// failed lookup of a module version, so that it's retried later. The
// kernel caches ENOENT results (see NegativeTimeout in MountFUSE), so a
// lookup that fails for a reason that might be transient must not return
// ENOENT.
func TestFUSEFailedLookupNotCached(t *testing.T) {
	mfs := newOfflineTestFS(t)
	tr := &failingTransport{}
	tr.down.Store(true)
	mfs.Client = &http.Client{Transport: tr}
	mnt := mountTestFUSE(t, mfs)

	for _, name := range []string{
		"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745/mem.go",
		"cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.mod",
	} {
		p := filepath.Join(mnt, name)
		tr.down.Store(true)
		_, err := os.Stat(p)
		if err == nil {
			t.Fatalf("Stat(%q) with network down succeeded", name)
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Stat(%q) with network down = %v; want an error other than ENOENT", name, err)
		}
		tr.down.Store(false)
		if _, err := os.Stat(p); err != nil {
			t.Errorf("Stat(%q) after network back: %v", name, err)
		}
	}
}

// TestFUSETSGo tests reading the synthetic Tailscale Go toolchain
// directory and its .extracted stamp file over FUSE.
func TestFUSETSGo(t *testing.T) {
	mnt := mountTestFUSE(t, newOfflineTestFS(t))

	const hash = "1cd3bf1a6eaf559aa8c00e749289559c884cef09"
	const wantExtracted = hash + "\n"
	extractedPath := filepath.Join(mnt, "tsgo-linux-amd64", hash+".extracted")

	fi, err := os.Stat(extractedPath)
	if err != nil {
		t.Fatalf("Stat(%q): %v", extractedPath, err)
	}
	if fi.Size() != int64(len(wantExtracted)) {
		t.Errorf("Stat(%q).Size() = %d; want %d", extractedPath, fi.Size(), len(wantExtracted))
	}
	got, err := os.ReadFile(extractedPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", extractedPath, err)
	}
	if string(got) != wantExtracted {
		t.Errorf("ReadFile(%q) = %q; want %q", extractedPath, got, wantExtracted)
	}

	readmePath := filepath.Join(mnt, "tsgo-linux-amd64", hash, "README")
	fi, err = os.Stat(readmePath)
	if err != nil {
		t.Fatalf("Stat(%q): %v", readmePath, err)
	}
	if fi.Size() != 3 {
		t.Errorf("Stat(%q).Size() = %d; want 3", readmePath, fi.Size())
	}
	got, err = os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", readmePath, err)
	}
	if len(got) != 3 {
		t.Errorf("ReadFile(%q) len = %d; want 3", readmePath, len(got))
	}
}

// requestCountingFS is a fuse.RawFileSystem that counts some of the
// requests that reach gomodfs.
type requestCountingFS struct {
	fuse.RawFileSystem

	mu       sync.Mutex
	lookups  map[string]int // by name
	reads    int
	readdirs int // READDIR and READDIRPLUS
}

func (c *requestCountingFS) Lookup(cancel <-chan struct{}, h *fuse.InHeader, name string, out *fuse.EntryOut) fuse.Status {
	c.mu.Lock()
	c.lookups[name]++
	c.mu.Unlock()
	return c.RawFileSystem.Lookup(cancel, h, name, out)
}

func (c *requestCountingFS) Read(cancel <-chan struct{}, in *fuse.ReadIn, buf []byte) (fuse.ReadResult, fuse.Status) {
	c.mu.Lock()
	c.reads++
	c.mu.Unlock()
	return c.RawFileSystem.Read(cancel, in, buf)
}

func (c *requestCountingFS) ReadDir(cancel <-chan struct{}, in *fuse.ReadIn, out *fuse.DirEntryList) fuse.Status {
	c.mu.Lock()
	c.readdirs++
	c.mu.Unlock()
	return c.RawFileSystem.ReadDir(cancel, in, out)
}

func (c *requestCountingFS) ReadDirPlus(cancel <-chan struct{}, in *fuse.ReadIn, out *fuse.DirEntryList) fuse.Status {
	c.mu.Lock()
	c.readdirs++
	c.mu.Unlock()
	return c.RawFileSystem.ReadDirPlus(cancel, in, out)
}

// counts returns the number of READ and READDIR(PLUS) requests so far.
func (c *requestCountingFS) counts() (reads, readdirs int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads, c.readdirs
}

// lookupCount returns the number of LOOKUP requests for name so far.
func (c *requestCountingFS) lookupCount(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lookups[name]
}

// mountCountingFUSE is like mountTestFUSE, but also returns a
// requestCountingFS that counts the requests that reach mfs.
func mountCountingFUSE(t *testing.T, mfs *FS) (string, *requestCountingFS) {
	t.Helper()
	c := &requestCountingFS{lookups: map[string]int{}}
	testHookWrapRawFS = func(rfs fuse.RawFileSystem) fuse.RawFileSystem {
		c.RawFileSystem = rfs
		return c
	}
	defer func() { testHookWrapRawFS = nil }()
	return mountTestFUSE(t, mfs), c
}

// TestFUSEReaddirKeepsKernelCache tests that listing a directory doesn't
// make the kernel drop what it has cached for the directory's entries.
// A READDIRPLUS looks up every entry, and if a lookup returned a new
// inode for a name the kernel already knew, the kernel would replace its
// inode, and with it the file's page cache, so the next read of the file
// would go to gomodfs again.
func TestFUSEReaddirKeepsKernelCache(t *testing.T) {
	mnt, c := mountCountingFUSE(t, newOfflineTestFS(t))

	dir := filepath.Join(mnt, "go4.org/mem@v0.0.0-20240501181205-ae6ca9944745")
	file := filepath.Join(dir, "fold.go")
	ino := func() uint64 {
		t.Helper()
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Sys().(*syscall.Stat_t).Ino
	}
	readFile := func() {
		t.Helper()
		if _, err := os.ReadFile(file); err != nil {
			t.Fatal(err)
		}
	}
	readDir := func() {
		t.Helper()
		if _, err := os.ReadDir(dir); err != nil {
			t.Fatal(err)
		}
	}

	ino1 := ino()
	readFile()
	readDir()
	reads1, readdirs1 := c.counts()
	if reads1 == 0 || readdirs1 == 0 {
		t.Fatalf("reads, readdirs = %d, %d; want both nonzero", reads1, readdirs1)
	}

	readDir()
	readFile()
	if ino2 := ino(); ino2 != ino1 {
		t.Errorf("inode number changed from %d to %d after listing its directory", ino1, ino2)
	}
	reads2, readdirs2 := c.counts()
	if reads2 != reads1 {
		t.Errorf("READ requests after rereading the file = %d; want %d (served from the page cache)", reads2, reads1)
	}
	if readdirs2 != readdirs1 {
		t.Errorf("READDIR requests after relisting the directory = %d; want %d (served from the kernel's cache)", readdirs2, readdirs1)
	}
}

// TestFUSENegativeLookupsCached tests that the kernel caches lookups
// that return ENOENT, so that cmd/go's many probes for files that don't
// exist (such as go.mod files in package directories and .partial files
// in cache/download) don't each go to gomodfs.
func TestFUSENegativeLookupsCached(t *testing.T) {
	mnt, c := mountCountingFUSE(t, newOfflineTestFS(t))

	const mem = "go4.org/mem@v0.0.0-20240501181205-ae6ca9944745"
	const memDL = "cache/download/go4.org/mem/@v/"
	for _, name := range []string{
		".git",
		"cache/.lock",
		"cache/download/.DS_Store",
		mem + "/go.work",
		mem + "/no-such-file.go",
		memDL + "v0.0.0-20240501181205-ae6ca9944745.zip.partial",
	} {
		p := filepath.Join(mnt, name)
		for range 3 {
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Stat(%q) = %v; want ENOENT", name, err)
			}
		}
		if n := c.lookupCount(filepath.Base(name)); n != 1 {
			t.Errorf("LOOKUP requests for %q after 3 stats = %d; want 1", name, n)
		}
	}
}
