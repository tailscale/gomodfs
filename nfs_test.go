// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package gomodfs

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tailscale/gomodfs/store"
	"github.com/tailscale/gomodfs/store/gitstore"
	"github.com/tailscale/gomodfs/store/remotestore"
	"github.com/tailscale/gomodfs/temp-dev-fork/willscott/go-nfs"
	nfsc "github.com/willscott/go-nfs-client/nfs"
	"github.com/willscott/go-nfs-client/nfs/rpc"
)

var testDataFiles = map[string]string{
	// Module with a slash in it.
	"https://proxy.golang.org/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.zip":  "go4.org-mem.zip",
	"https://proxy.golang.org/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.info": "go4.org-mem.info",
	"https://proxy.golang.org/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.mod":  "go4.org-mem.mod",

	// Module without a slash in it.
	"https://proxy.golang.org/go4.org/@v/v0.0.0-20230225012048-214862532bf5.zip":  "go4.org.zip",
	"https://proxy.golang.org/go4.org/@v/v0.0.0-20230225012048-214862532bf5.info": "go4.org.info",
	"https://proxy.golang.org/go4.org/@v/v0.0.0-20230225012048-214862532bf5.mod":  "go4.org.mod",

	// Module with an uppercase letter.
	"https://proxy.golang.org/github.com/!azure/azure-sdk-for-go/sdk/azcore/@v/v1.11.0.zip":  "azcore.zip",
	"https://proxy.golang.org/github.com/!azure/azure-sdk-for-go/sdk/azcore/@v/v1.11.0.info": "azcore.info",
	"https://proxy.golang.org/github.com/!azure/azure-sdk-for-go/sdk/azcore/@v/v1.11.0.mod":  "azcore.mod",

	// tsgo tarball (fake small one with a couple files)
	"https://github.com/tailscale/go/releases/download/build-1cd3bf1a6eaf559aa8c00e749289559c884cef09/linux-amd64.tar.gz": "tsgo-linux-amd64-201d890b623f580985ba2e7610dff7b6f3fcefcd.tar.gz",

	// go-scp module with "exotic" filenames in its zip
	// See https://github.com/tailscale/gomodfs/issues/15
	"https://proxy.golang.org/github.com/bramvdbogaerde/go-scp/@v/v1.4.0.mod":  "go-scp-1.4.0.mod",
	"https://proxy.golang.org/github.com/bramvdbogaerde/go-scp/@v/v1.4.0.info": "go-scp-1.4.0.info",
	"https://proxy.golang.org/github.com/bramvdbogaerde/go-scp/@v/v1.4.0.zip":  "go-scp-1.4.0.zip",
}

type testDataTransport struct{}

func (testDataTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != "GET" {
		return nil, fmt.Errorf("unexpected non-GET test request: %s %s", r.Method, r.URL)
	}
	file, ok := testDataFiles[r.URL.String()]
	if !ok {
		return nil, fmt.Errorf("unexpected test request: %s %s", r.Method, r.URL)
	}
	rc, err := os.Open("testdata/" + file)
	if err != nil {
		return nil, err
	}
	fi, err := rc.Stat()
	if err != nil {
		rc.Close()
		return nil, err
	}
	return &http.Response{
		Body:          rc,
		ContentLength: fi.Size(),
		StatusCode:    http.StatusOK,
	}, nil
}

func wantRegSize(t *testing.T, nh *NFSHandler, path string, want int64) {
	t.Helper()
	fi, err := nh.billyFS().Lstat(path)
	if err != nil {
		t.Fatalf("failed to stat file %q: %v", path, err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("expected file mode to be regular file, got %v", fi.Mode())
	}
	if got := fi.Size(); got != want {
		t.Fatalf("file size of %q = %d; want %d", path, got, want)
	}
}

func wantCachedModules(t *testing.T, nh *NFSHandler, want []string) {
	t.Helper()
	mvs, err := nh.fs.Store.CachedModules(context.Background())
	if err != nil {
		t.Fatalf("Failed to get cached modules: %v", err)
	}
	got := make([]string, len(mvs))
	for i, mv := range mvs {
		got[i] = fmt.Sprintf("%s@%s", mv.Module, mv.Version)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("got cached modules %v; want %v", got, want)
	}
}

// pathAndParentPaths returns an iterator yielding first s
// and then all its parents. e.g. "foo/bar/baz", "foo/bar", "foo", "".
func pathAndParentPaths(s string) iter.Seq[string] {
	return func(yield func(string) bool) {
		if !yield(s) {
			return
		}
		for {
			s2 := path.Dir(s)
			if s2 == "." {
				s2 = ""
			}
			if s == s2 || !yield(s2) {
				return
			}
			s = s2
		}
	}
}

func testGitDir(t testing.TB) string {
	t.Helper()
	gitDir := t.TempDir()

	// On failure, log any open handles to help debugging Windows file locking
	// issues. (We once had a bug where gitstore's git subprocesses weren't
	// being cleaned up properly.)
	t.Cleanup(func() {
		if !t.Failed() || runtime.GOOS != "windows" {
			return
		}
		handlePath := ensureHandle(t)
		if handlePath == "" {
			return
		}
		// This command lists all handles open for the specific directory
		// -a: Dump all info
		// -u: Show user
		// -nobanner: cleaner output
		cmd := exec.Command(handlePath, "-a", "-u", "-nobanner", gitDir)
		out, err := cmd.CombinedOutput()
		if err == nil && len(out) > 0 {
			t.Logf("DEBUG: Open handles for %s:\n%s", gitDir, out)
		}
	})

	cmd := exec.Command("git", "init")
	cmd.Dir = gitDir
	if err := cmd.Run(); err != nil {
		t.Fatalf("Failed to init git repo: %v", err)
	}
	return gitDir
}

func addStopGitStoreCleanup(t testing.TB, store *gitstore.Storage) {
	t.Cleanup(func() {
		err := store.StopGitHelperProcess()
		t.Logf("gitstore(%p): StopGitHelperProcess returned: %v", store, err)

		// On Windows, empirically we have to wait for up to a second for
		// the os.Process (despite Wait returning success) to fully release
		// its file handles. Sigh.
		if runtime.GOOS == "windows" {
			const sleepDur = 50 * time.Millisecond
			for range 2 * time.Second / sleepDur {
				if err := os.RemoveAll(store.GitRepo); err == nil {
					t.Logf("gitstore %p cleanup successful", store)
					return
				}
				time.Sleep(sleepDur)
			}
		}
	})
}

func testNFSHandler(t testing.TB, gitCacheDir string) *NFSHandler {
	t.Helper()
	store := &gitstore.Storage{GitRepo: gitCacheDir}
	addStopGitStoreCleanup(t, store)
	mfs := &FS{
		Store: store,
		Client: &http.Client{
			Transport: testDataTransport{},
		},
		Logf: t.Logf,
	}
	return mfs.NFSHandler().(*NFSHandler)
}

func TestNFSHandlesBase(t *testing.T) {
	gitCacheDir := testGitDir(t)
	connect := func() *NFSHandler { return testNFSHandler(t, gitCacheDir) }

	tests := []string{
		"cache/download",
		"cache",
		"",
		".foo", // something known to be NotExist, not baked-in
	}
	for _, path := range tests {
		nh := connect()
		h := nh.ToHandle(nh.billyFS(), splitSegs(path))

		nh2 := connect()
		_, gotSegs, err := nh2.FromHandle(h)
		if err != nil {
			t.Errorf("FromHandle(handle(%q)) error: %v", path, err)
			continue
		}
		gotPath := joinSegs(gotSegs)
		if gotPath != path {
			pp := parsePath(path)
			if pp.NotExist && gotPath == ".not-exist-path" {
				// that's okay
				continue
			}
			t.Errorf("FromHandle(handle of %q) didn't round trip; went to %q instead", path, gotPath)
		}

	}

}

func TestNFSHandles(t *testing.T) {
	gitCacheDir := testGitDir(t)
	connect := func() *NFSHandler { return testNFSHandler(t, gitCacheDir) }

	// Two connections. We test that handles from the first are usable with the
	// second one, simulating a reconnect.
	h1 := connect()
	h2 := connect()

	paths := []string{
		"cache/download",
		statusFile,

		"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745/LICENSE",
		"go4.org@v0.0.0-20230225012048-214862532bf5/.travis.yml",
		"go4.org@v0.0.0-20230225012048-214862532bf5/media/heif/heif.go",
		"github.com/!azure/azure-sdk-for-go/sdk/azcore@v1.11.0/arm/runtime/policy_trace_namespace_test.go",

		"cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.info",
		"cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.mod",
		"cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.ziphash",
		"cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.zip",
		"tsgo-linux-amd64/1cd3bf1a6eaf559aa8c00e749289559c884cef09.extracted",
		"tsgo-linux-amd64/1cd3bf1a6eaf559aa8c00e749289559c884cef09/fake.bash",
		"tsgo-linux-amd64/1cd3bf1a6eaf559aa8c00e749289559c884cef09/bin/gofmt",
	}
	pathHandle := map[string][]byte{}
	for _, path := range paths {
		for path := range pathAndParentPaths(path) {
			if _, ok := pathHandle[path]; ok {
				continue
			}
			handle := h1.ToHandle(h1.billyFS(), splitSegs(path))
			pathHandle[path] = handle
		}
	}

	wantCachedModules(t, h1, []string{})

	// Fault stuff in.
	wantRegSize(t, h1, "go4.org/mem@v0.0.0-20240501181205-ae6ca9944745/LICENSE", 11358)
	wantCachedModules(t, h1, []string{
		"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745",
	})

	wantRegSize(t, h1, "go4.org@v0.0.0-20230225012048-214862532bf5/media/heif/heif.go", 7434)
	wantRegSize(t, h1, "tsgo-linux-amd64/1cd3bf1a6eaf559aa8c00e749289559c884cef09.extracted", 41)
	wantRegSize(t, h1, "tsgo-linux-amd64/1cd3bf1a6eaf559aa8c00e749289559c884cef09/README", 3)
	wantRegSize(t, h1, "tsgo-linux-amd64/1cd3bf1a6eaf559aa8c00e749289559c884cef09/bin/gofmt", 49)
	wantRegSize(t, h1, "github.com/!azure/azure-sdk-for-go/sdk/azcore@v1.11.0/arm/runtime/policy_trace_namespace_test.go", 3215)
	wantCachedModules(t, h1, []string{
		"go4.org@v0.0.0-20230225012048-214862532bf5",
		"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745",
		"github.com/Azure/azure-sdk-for-go/sdk/azcore@v1.11.0",
		"github.com/tailscale/go@tsgo-linux-amd64-1cd3bf1a6eaf559aa8c00e749289559c884cef09",
	})

	for _, path := range slices.Sorted(maps.Keys(pathHandle)) {
		handle := pathHandle[path]
		t.Logf("checking path %q (which mapped to %02x)", path, handle)
		_, segments, err := h2.FromHandle(handle)
		if err != nil {
			t.Errorf("Failed to get segments from handle of %q: %v", path, err)
			continue
		}
		gotPath := strings.Join(segments, "/")
		if gotPath != path {
			t.Errorf("FromHandle(handle of %q) didn't round trip; went to %q instead", path, gotPath)
		}
	}
}

func TestZipFile(t *testing.T) {
	gitCacheDir := testGitDir(t)
	h := testNFSHandler(t, gitCacheDir)

	// Trigger download of the go4.org/mem module.
	wantRegSize(t, h, "go4.org/mem@v0.0.0-20240501181205-ae6ca9944745/LICENSE", 11358)

	// Read the synthetic .zip file in small chunks, as an NFS client can.
	zipPath := "cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.zip"
	ctx := context.Background()
	zh := h.ToHandle(h.billyFS(), splitSegs(zipPath))
	var data []byte
	for {
		res, err := h.OnNFSRead(ctx, zh, uint64(len(data)), 1000)
		if err != nil {
			t.Fatalf("OnNFSRead(%q, %d): %v", zipPath, len(data), err)
		}
		data = append(data, res.Data...)
		if res.EOF {
			if res.Attr.Filesize != uint64(len(data)) {
				t.Errorf("Filesize = %d; want %d", res.Attr.Filesize, len(data))
			}
			break
		}
		if len(res.Data) == 0 {
			t.Fatal("OnNFSRead returned no data and no EOF")
		}
	}

	// checkZipHash checks the contents of the archive. Here, check only
	// that NFS reads return the same bytes.
	archive, err := h.fs.getZipArchive(ctx, store.ModuleVersion{
		Module:  "go4.org/mem",
		Version: "v0.0.0-20240501181205-ae6ca9944745",
	})
	if err != nil {
		t.Fatal(err)
	}
	want, err := io.ReadAll(io.NewSectionReader(archive, 0, archive.Size()))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, want) {
		t.Errorf("NFS reads returned %d bytes that differ from the archive (%d bytes)", len(data), len(want))
	}

	// Verify stat returns the correct size.
	fi, err := h.billyFS().Lstat(zipPath)
	if err != nil {
		t.Fatalf("Lstat(%q): %v", zipPath, err)
	}
	if fi.Size() != int64(len(data)) {
		t.Errorf("Lstat size = %d; want %d", fi.Size(), len(data))
	}
}

var (
	handleOnce sync.Once
	handlePath string
	handleErr  error
)

// ensureHandle fetches Sysinternals handle.exe if it's not already on PATH.
// It returns the path to handle.exe, or "" if unavailable.
func ensureHandle(t testing.TB) string {
	t.Helper()

	handleOnce.Do(func() {
		if p, err := exec.LookPath("handle.exe"); err == nil {
			handlePath = p
			return
		}
		if os.Getenv("CI") != "true" {
			t.Logf("handle.exe not found on PATH and not in CI; skipping download")
			return
		}

		// 2. Download from Sysinternals
		const url = "https://download.sysinternals.com/files/Handle.zip"

		tmpDir := t.TempDir()
		hc := &http.Client{
			Timeout: 30 * time.Second,
		}

		zipPath := filepath.Join(tmpDir, "Handle.zip")
		resp, err := hc.Get(url)
		if err != nil {
			handleErr = fmt.Errorf("download handle from %s: %w", url, err)
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			handleErr = fmt.Errorf("download handle: unexpected HTTP status %s", resp.Status)
			return
		}

		f, err := os.Create(zipPath)
		if err != nil {
			handleErr = fmt.Errorf("create zip file: %w", err)
			return
		}
		if _, err := io.Copy(f, resp.Body); err != nil {
			f.Close()
			handleErr = fmt.Errorf("write zip file: %w", err)
			return
		}
		if err := f.Close(); err != nil {
			handleErr = fmt.Errorf("close zip file: %w", err)
			return
		}

		r, err := zip.OpenReader(zipPath)
		if err != nil {
			handleErr = fmt.Errorf("open zip: %w", err)
			return
		}
		defer r.Close()

		var exeFound bool
		for _, zf := range r.File {
			if zf.FileInfo().IsDir() {
				continue
			}
			if zf.Name != "handle.exe" && zf.Name != "Handle.exe" {
				continue
			}
			rc, err := zf.Open()
			if err != nil {
				handleErr = fmt.Errorf("open %s in zip: %w", zf.Name, err)
				return
			}
			defer rc.Close()

			dst := filepath.Join(tmpDir, "handle.exe")
			out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
			if err != nil {
				handleErr = fmt.Errorf("create handle.exe: %w", err)
				return
			}
			if _, err := io.Copy(out, rc); err != nil {
				out.Close()
				handleErr = fmt.Errorf("write handle.exe: %w", err)
				return
			}
			if err := out.Close(); err != nil {
				handleErr = fmt.Errorf("close handle.exe: %w", err)
				return
			}

			handlePath = dst
			exeFound = true
			break
		}

		if !exeFound && handleErr == nil {
			handleErr = fmt.Errorf("handle.exe not found in downloaded zip")
		}
	})

	if handleErr != nil {
		t.Logf("handle.exe unavailable: %v", handleErr)
		return ""
	}
	return handlePath
}

// wantReadDir checks that the NFS ReadDir of dir returns exactly the entries
// named in want, in any order.
func wantReadDir(t *testing.T, nh *NFSHandler, dir string, want []string) {
	t.Helper()
	fis, err := nh.billyFS().ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	var got []string
	for _, fi := range fis {
		got = append(got, fi.Name())
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("ReadDir(%q) = %v; want %v", dir, got, want)
	}
}

// TestNFSReadDir tests that directories outside of a module's zip contents
// list the module versions known so far, as goimports and other tools that
// walk the GOMODCACHE need to find them.
func TestNFSReadDir(t *testing.T) {
	gitCacheDir := testGitDir(t)
	h1 := testNFSHandler(t, gitCacheDir)

	const (
		azcore  = "github.com/!azure/azure-sdk-for-go/sdk/azcore@v1.11.0"
		go4mem  = "go4.org/mem@v0.0.0-20240501181205-ae6ca9944745"
		go4root = "go4.org@v0.0.0-20230225012048-214862532bf5"
	)

	// Nothing's been fetched yet, so nothing's listed.
	wantReadDir(t, h1, "", []string{statusFile, "cache", openSetFile.Name()})
	wantReadDir(t, h1, "cache", []string{"download", openSetFile.Name()})
	wantReadDir(t, h1, "github.com", []string{openSetFile.Name()})

	// Fault stuff in.
	wantRegSize(t, h1, go4mem+"/LICENSE", 11358)
	wantRegSize(t, h1, go4root+"/media/heif/heif.go", 7434)
	wantRegSize(t, h1, azcore+"/arm/runtime/policy_trace_namespace_test.go", 3215)
	wantRegSize(t, h1, "tsgo-linux-amd64/1cd3bf1a6eaf559aa8c00e749289559c884cef09/bin/gofmt", 49)

	// The Tailscale Go toolchain is intentionally not listed at the root.
	wantReadDir(t, h1, "", []string{statusFile, "cache", openSetFile.Name(), "github.com", "go4.org", go4root})
	wantReadDir(t, h1, "go4.org", []string{openSetFile.Name(), "mem@v0.0.0-20240501181205-ae6ca9944745"})
	wantReadDir(t, h1, "github.com", []string{openSetFile.Name(), "!azure"})
	wantReadDir(t, h1, "github.com/!azure", []string{openSetFile.Name(), "azure-sdk-for-go"})
	wantReadDir(t, h1, "github.com/!azure/azure-sdk-for-go", []string{openSetFile.Name(), "sdk"})
	wantReadDir(t, h1, "github.com/!azure/azure-sdk-for-go/sdk", []string{openSetFile.Name(), "azcore@v1.11.0"})
	wantReadDir(t, h1, "github.com/nothing-here", []string{openSetFile.Name()})
	wantReadDir(t, h1, "tsgo-linux-amd64", []string{openSetFile.Name()})

	// A new FS on the same store (simulating a restart) should list what's
	// in the store, not just what it's fetched itself.
	h2 := testNFSHandler(t, gitCacheDir)
	wantReadDir(t, h2, "", []string{statusFile, "cache", openSetFile.Name(), "github.com", "go4.org", go4root})
	wantReadDir(t, h2, "github.com/!azure/azure-sdk-for-go/sdk", []string{openSetFile.Name(), "azcore@v1.11.0"})
}

// TestNFSStoreFailureNotNoEnt tests that when the remote store fails after
// retries are exhausted, NFS LOOKUP and READ return NFS3ERR_IO rather than
// NFS3ERR_NOENT, so that NFS clients do not cache the failure as a negative
// dentry. Definitive non-existent paths must still return NFS3ERR_NOENT.
func TestNFSStoreFailureNotNoEnt(t *testing.T) {
	gs := &gitstore.Storage{GitRepo: testGitDir(t)}
	addStopGitStoreCleanup(t, gs)
	serverFS := &FS{
		Store:  gs,
		Client: &http.Client{Transport: testDataTransport{}},
		Logf:   t.Logf,
	}
	storeHandler := remotestore.Handler(serverFS)

	var down atomic.Bool
	down.Store(true)
	storeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "store down", http.StatusServiceUnavailable)
			return
		}
		storeHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(storeSrv.Close)

	remote := &remotestore.Store{
		BaseURL:          storeSrv.URL,
		PrefetchInFlight: -1,
		RetryTimeout:     -1, // fail immediately to test post-retry NFS error mapping
	}
	t.Cleanup(func() { remote.Close() })

	clientFS := &FS{
		Store:    remote,
		ReadOnly: true,
		Logf:     t.Logf,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go (&nfs.Server{Handler: clientFS.NFSHandler()}).Serve(ln)

	// go-nfs-client's DialTCP binds a random ephemeral source port, which can
	// collide with an existing local socket. Retry on bind conflicts.
	var rpcConn *rpc.Client
	for range 10 {
		rpcConn, err = rpc.DialTCP(ln.Addr().Network(), ln.Addr().String(), false)
		if err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rpcConn.Close() })

	var mounter nfsc.Mount
	mounter.Client = rpcConn
	target, err := mounter.Mount("/", rpc.AuthNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounter.Unmount() })

	wantNFSIO := func(path string) {
		t.Helper()
		_, _, err := target.Lookup(path)
		if err == nil {
			t.Fatalf("Lookup(%q) while store down succeeded; want NFS3ERR_IO", path)
		}
		if errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Lookup(%q) while store down returned NFS3ERR_NOENT; must not be negative-cacheable", path)
		}
		var nfsErr *nfsc.Error
		if !errors.As(err, &nfsErr) || nfsErr.ErrorNum != uint32(nfs.NFSStatusIO) {
			t.Fatalf("Lookup(%q) while store down = %v; want NFS3ERR_IO (%d)", path, err, nfs.NFSStatusIO)
		}
	}

	const (
		modDir  = "go4.org/mem@v0.0.0-20240501181205-ae6ca9944745"
		modFile = "cache/download/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745.mod"
	)

	// While the remote store is down, lookups of module directories and
	// metadata files must return NFS3ERR_IO, not NFS3ERR_NOENT.
	wantNFSIO(modDir)
	wantNFSIO(modFile)

	// Paths that can never exist still return NFS3ERR_NOENT even when the store is down.
	if _, _, err := target.Lookup(".git"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Lookup(.git) = %v; want NFS3ERR_NOENT", err)
	}

	// Bring the store back up and verify that lookups and reads now succeed.
	down.Store(false)
	if _, _, err := target.Lookup(modDir); err != nil {
		t.Fatalf("Lookup(%q) after store recovery: %v", modDir, err)
	}
	if _, _, err := target.Lookup(modFile); err != nil {
		t.Fatalf("Lookup(%q) after store recovery: %v", modFile, err)
	}

	// A nonexistent file inside an existing module version is definitive and
	// must return NFS3ERR_NOENT.
	if _, _, err := target.Lookup(modDir + "/no-such-file.go"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Lookup(no-such-file.go) = %v; want NFS3ERR_NOENT", err)
	}

	// If the store goes down again after the modmap is cached, reading an
	// uncached file must also return NFS3ERR_IO rather than NFS3ERR_NOENT.
	down.Store(true)
	f, err := target.Open(modDir + "/mem.go")
	if err != nil {
		t.Fatalf("Open(mem.go): %v", err)
	}
	defer f.Close()
	buf := make([]byte, 64)
	_, err = f.Read(buf)
	if err == nil {
		t.Fatal("Read(mem.go) while store down succeeded; want NFS3ERR_IO")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Read(mem.go) while store down returned NFS3ERR_NOENT; want NFS3ERR_IO")
	}
	var nfsErr *nfsc.Error
	if !errors.As(err, &nfsErr) || nfsErr.ErrorNum != uint32(nfs.NFSStatusIO) {
		t.Fatalf("Read(mem.go) while store down = %v; want NFS3ERR_IO (%d)", err, nfs.NFSStatusIO)
	}

	// Once the store comes back up, reading the file succeeds.
	down.Store(false)
	n, err := f.Read(buf)
	if err != nil {
		t.Fatalf("Read(mem.go) after store recovery: %v", err)
	}
	if n == 0 {
		t.Fatal("Read(mem.go) returned 0 bytes")
	}
}
