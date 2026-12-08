// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// no FUSE support on Windows

//go:build !windows

package gomodfs

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/tailscale/gomodfs/store/gitstore"
)

var debugFUSE = flag.Bool("debug-fuse", false, "verbose FUSE debugging")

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
