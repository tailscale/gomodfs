// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package gomodfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/tailscale/gomodfs/store"
	"github.com/tailscale/gomodfs/store/gitstore"
	"github.com/tailscale/gomodfs/store/remotestore"
)

func TestRemoteStore(t *testing.T) {
	// Set up a git-backed server store with testDataTransport for HTTP.
	gitDir := testGitDir(t)
	serverStore := &gitstore.Storage{GitRepo: gitDir}
	addStopGitStoreCleanup(t, serverStore)

	serverFS := &FS{
		Store: serverStore,
		Client: &http.Client{
			Transport: testDataTransport{},
		},
		Logf: t.Logf,
	}

	// Start the HTTP test server with the remotestore handler.
	ts := httptest.NewServer(remotestore.Handler(serverFS))
	t.Cleanup(ts.Close)

	// Create the client store pointing at the test server.
	clientStore := &remotestore.Store{
		BaseURL: ts.URL,
	}
	t.Cleanup(func() { clientStore.Close() })

	ctx := t.Context()

	mv := store.ModuleVersion{
		Module:  "go4.org/mem",
		Version: "v0.0.0-20240501181205-ae6ca9944745",
	}

	// Test GetZipRoot: should trigger on-demand download on the server side.
	mh, err := clientStore.GetZipRoot(ctx, mv)
	if err != nil {
		t.Fatalf("GetZipRoot: %v", err)
	}
	if mh == nil {
		t.Fatal("GetZipRoot returned nil handle")
	}

	// Test CachedModules: should include the module we just fetched.
	cached, err := clientStore.CachedModules(ctx)
	if err != nil {
		t.Fatalf("CachedModules: %v", err)
	}
	if len(cached) != 1 || cached[0] != mv {
		t.Fatalf("CachedModules = %v; want [%v]", cached, mv)
	}

	// Test Stat on a file.
	fi, err := clientStore.Stat(ctx, mh, "mem.go")
	if err != nil {
		t.Fatalf("Stat(mem.go): %v", err)
	}
	if fi.IsDir() {
		t.Fatal("Stat(mem.go): expected regular file, got dir")
	}
	if fi.Size() == 0 {
		t.Fatal("Stat(mem.go): expected non-zero size")
	}

	// Test Stat on a directory.
	fi, err = clientStore.Stat(ctx, mh, "")
	if err != nil {
		t.Fatalf("Stat(root): %v", err)
	}
	if !fi.IsDir() {
		t.Fatal("Stat(root): expected directory")
	}

	// Test Readdir on root.
	ents, err := clientStore.Readdir(ctx, mh, "")
	if err != nil {
		t.Fatalf("Readdir(root): %v", err)
	}
	if len(ents) == 0 {
		t.Fatal("Readdir(root): expected non-empty directory")
	}
	// Verify LICENSE exists in root.
	var foundLicense bool
	for _, ent := range ents {
		if ent.Name == "LICENSE" {
			foundLicense = true
			break
		}
	}
	if !foundLicense {
		t.Fatalf("Readdir(root): expected to find LICENSE, got entries: %v", ents)
	}

	// Test GetFile.
	data, err := clientStore.GetFile(ctx, mh, "LICENSE")
	if err != nil {
		t.Fatalf("GetFile(LICENSE): %v", err)
	}
	if len(data) == 0 {
		t.Fatal("GetFile(LICENSE): expected non-empty data")
	}

	// Test GetFile on non-existent file.
	_, err = clientStore.GetFile(ctx, mh, "nonexistent.go")
	if err == nil {
		t.Fatal("GetFile(nonexistent.go): expected error")
	}

	// Test GetInfoFile (triggers server-side download of .info file).
	infoData, err := clientStore.GetInfoFile(ctx, mv)
	if err != nil {
		t.Fatalf("GetInfoFile: %v", err)
	}
	if len(infoData) == 0 {
		t.Fatal("GetInfoFile: expected non-empty data")
	}

	// Test GetModFile.
	modData, err := clientStore.GetModFile(ctx, mv)
	if err != nil {
		t.Fatalf("GetModFile: %v", err)
	}
	if len(modData) == 0 {
		t.Fatal("GetModFile: expected non-empty data")
	}

	// Test GetZipHash.
	zipHash, err := clientStore.GetZipHash(ctx, mh)
	if err != nil {
		t.Fatalf("GetZipHash: %v", err)
	}
	if len(zipHash) == 0 {
		t.Fatal("GetZipHash: expected non-empty data")
	}

	// Test caching: second GetZipRoot should use cache.
	mh2, err := clientStore.GetZipRoot(ctx, mv)
	if err != nil {
		t.Fatalf("second GetZipRoot: %v", err)
	}
	if mh2 != mh {
		t.Fatal("second GetZipRoot returned different handle; expected cache hit")
	}

	// Test unknown module returns ErrCacheMiss when the server is read-only.
	serverFS.ReadOnly = true
	unknownMV := store.ModuleVersion{
		Module:  "example.com/nonexistent",
		Version: "v0.0.1",
	}
	_, err = clientStore.GetZipRoot(ctx, unknownMV)
	if !errors.Is(err, store.ErrCacheMiss) {
		t.Fatalf("GetZipRoot on unknown module = %v; want store.ErrCacheMiss", err)
	}

	// Test write methods return errReadOnly.
	if err := clientStore.PutModFile(ctx, mv, nil); err == nil {
		t.Fatal("PutModFile: expected error")
	}
	if err := clientStore.PutInfoFile(ctx, mv, nil); err == nil {
		t.Fatal("PutInfoFile: expected error")
	}
	if _, err := clientStore.PutModule(ctx, mv, store.PutModuleData{}); err == nil {
		t.Fatal("PutModule: expected error")
	}
}

func TestRemoteStoreMultipleModules(t *testing.T) {
	gitDir := testGitDir(t)
	serverStore := &gitstore.Storage{GitRepo: gitDir}
	addStopGitStoreCleanup(t, serverStore)

	serverFS := &FS{
		Store: serverStore,
		Client: &http.Client{
			Transport: testDataTransport{},
		},
		Logf: t.Logf,
	}

	ts := httptest.NewServer(remotestore.Handler(serverFS))
	t.Cleanup(ts.Close)

	clientStore := &remotestore.Store{
		BaseURL: ts.URL,
	}
	t.Cleanup(func() { clientStore.Close() })

	ctx := t.Context()

	modules := []store.ModuleVersion{
		{Module: "go4.org/mem", Version: "v0.0.0-20240501181205-ae6ca9944745"},
		{Module: "go4.org", Version: "v0.0.0-20230225012048-214862532bf5"},
		{Module: "github.com/Azure/azure-sdk-for-go/sdk/azcore", Version: "v1.11.0"},
	}

	for _, mv := range modules {
		mh, err := clientStore.GetZipRoot(ctx, mv)
		if err != nil {
			t.Fatalf("GetZipRoot(%v): %v", mv, err)
		}
		if mh == nil {
			t.Fatalf("GetZipRoot(%v): nil handle", mv)
		}
	}

	// Verify CachedModules contains all three.
	cached, err := clientStore.CachedModules(ctx)
	if err != nil {
		t.Fatalf("CachedModules: %v", err)
	}
	gotNames := make([]string, len(cached))
	for i, mv := range cached {
		gotNames[i] = fmt.Sprintf("%s@%s", mv.Module, mv.Version)
	}
	slices.Sort(gotNames)
	wantNames := []string{
		"github.com/Azure/azure-sdk-for-go/sdk/azcore@v1.11.0",
		"go4.org/mem@v0.0.0-20240501181205-ae6ca9944745",
		"go4.org@v0.0.0-20230225012048-214862532bf5",
	}
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("CachedModules = %v; want %v", gotNames, wantNames)
	}
}

func TestRemoteStoreReaddir(t *testing.T) {
	gitDir := testGitDir(t)
	serverStore := &gitstore.Storage{GitRepo: gitDir}
	addStopGitStoreCleanup(t, serverStore)

	serverFS := &FS{
		Store: serverStore,
		Client: &http.Client{
			Transport: testDataTransport{},
		},
		Logf: t.Logf,
	}

	ts := httptest.NewServer(remotestore.Handler(serverFS))
	t.Cleanup(ts.Close)

	clientStore := &remotestore.Store{
		BaseURL: ts.URL,
	}
	t.Cleanup(func() { clientStore.Close() })

	ctx := t.Context()

	// Use go4.org which has subdirectories.
	mv := store.ModuleVersion{
		Module:  "go4.org",
		Version: "v0.0.0-20230225012048-214862532bf5",
	}
	mh, err := clientStore.GetZipRoot(ctx, mv)
	if err != nil {
		t.Fatalf("GetZipRoot: %v", err)
	}

	// Readdir on root should list some dirs.
	rootEnts, err := clientStore.Readdir(ctx, mh, "")
	if err != nil {
		t.Fatalf("Readdir(root): %v", err)
	}

	var gotDirs []string
	for _, ent := range rootEnts {
		if ent.Mode.IsDir() {
			gotDirs = append(gotDirs, ent.Name)
		}
	}
	slices.Sort(gotDirs)

	// go4.org has subdirectories like "media", etc.
	if len(gotDirs) == 0 {
		t.Fatal("Readdir(root): expected directories in go4.org module")
	}

	// Stat a known directory.
	fi, err := clientStore.Stat(ctx, mh, gotDirs[0])
	if err != nil {
		t.Fatalf("Stat(%s): %v", gotDirs[0], err)
	}
	if !fi.IsDir() {
		t.Fatalf("Stat(%s): expected directory", gotDirs[0])
	}

	// GetFile on a directory should return ErrIsDir.
	_, err = clientStore.GetFile(ctx, mh, gotDirs[0])
	if err == nil {
		t.Fatal("GetFile on directory: expected error")
	}
}

func TestRemoteStoreModMapLZ4Required(t *testing.T) {
	gitDir := testGitDir(t)
	serverStore := &gitstore.Storage{GitRepo: gitDir}
	addStopGitStoreCleanup(t, serverStore)

	serverFS := &FS{
		Store: serverStore,
		Client: &http.Client{
			Transport: testDataTransport{},
		},
		Logf: t.Logf,
	}

	ts := httptest.NewServer(remotestore.Handler(serverFS))
	t.Cleanup(ts.Close)

	// Make a direct request without Accept-Encoding: lz4.
	req, err := http.NewRequestWithContext(context.Background(), "GET",
		ts.URL+"/api/v1/modmap/go4.org/mem/@v/v0.0.0-20240501181205-ae6ca9944745", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotAcceptable {
		t.Fatalf("expected 406 Not Acceptable, got %s", resp.Status)
	}
}

// Verify the FS type satisfies the FSBackend interface used by the handler.
var _ remotestore.FSBackend = (*FS)(nil)

func TestRemoteStoreFileMode(t *testing.T) {
	gitDir := testGitDir(t)
	serverStore := &gitstore.Storage{GitRepo: gitDir}
	addStopGitStoreCleanup(t, serverStore)

	serverFS := &FS{
		Store: serverStore,
		Client: &http.Client{
			Transport: testDataTransport{},
		},
		Logf: t.Logf,
	}

	ts := httptest.NewServer(remotestore.Handler(serverFS))
	t.Cleanup(ts.Close)

	clientStore := &remotestore.Store{
		BaseURL: ts.URL,
	}
	t.Cleanup(func() { clientStore.Close() })

	ctx := t.Context()

	mv := store.ModuleVersion{
		Module:  "go4.org/mem",
		Version: "v0.0.0-20240501181205-ae6ca9944745",
	}
	mh, err := clientStore.GetZipRoot(ctx, mv)
	if err != nil {
		t.Fatalf("GetZipRoot: %v", err)
	}

	fi, err := clientStore.Stat(ctx, mh, "mem.go")
	if err != nil {
		t.Fatalf("Stat(mem.go): %v", err)
	}
	if fi.Mode()&fs.ModeDir != 0 {
		t.Fatal("Stat(mem.go): file should not be a directory")
	}
	if fi.Mode().Perm() == 0 {
		t.Fatal("Stat(mem.go): file should have non-zero permissions")
	}
}

// TestRemoteStoreServerFileCache tests that the remote store API's handler
// serves repeated reads of a file from its FS's file cache, not the store.
func TestRemoteStoreServerFileCache(t *testing.T) {
	gs := &gitstore.Storage{GitRepo: testGitDir(t)}
	addStopGitStoreCleanup(t, gs)
	cs := &getFileCountingStore{Store: gs}
	serverFS := &FS{
		Store: cs,
		Client: &http.Client{
			Transport: testDataTransport{},
		},
		Logf: t.Logf,
	}
	ts := httptest.NewServer(remotestore.Handler(serverFS))
	t.Cleanup(ts.Close)

	ctx := t.Context()
	mv := store.ModuleVersion{
		Module:  "go4.org/mem",
		Version: "v0.0.0-20240501181205-ae6ca9944745",
	}

	// Each client is a separate guest, with no cache shared between them.
	var want []byte
	for i := range 3 {
		// No prefetching, which would read the module's other files.
		clientStore := &remotestore.Store{BaseURL: ts.URL, PrefetchInFlight: -1}
		t.Cleanup(func() { clientStore.Close() })
		mh, err := clientStore.GetZipRoot(ctx, mv)
		if err != nil {
			t.Fatalf("GetZipRoot: %v", err)
		}
		got, err := clientStore.GetFile(ctx, mh, "mem.go")
		if err != nil {
			t.Fatalf("GetFile: %v", err)
		}
		if i == 0 {
			want = got
		} else if string(got) != string(want) {
			t.Fatalf("client %d got different mem.go contents", i)
		}
	}
	if got := cs.getFiles.Load(); got != 1 {
		t.Errorf("server store GetFile calls = %d; want 1", got)
	}
}

// TestRemoteStoreServerRestartMidStream tests reading through a remotestore
// client while the backing remotestore.Handler server is killed mid-stream
// and restarted on a different port behind the same hostname.
func TestRemoteStoreServerRestartMidStream(t *testing.T) {
	newServerFS := func() *FS {
		gs := &gitstore.Storage{GitRepo: testGitDir(t)}
		addStopGitStoreCleanup(t, gs)
		return &FS{
			Store: gs,
			Client: &http.Client{
				Transport: testDataTransport{},
			},
			Logf: t.Logf,
		}
	}

	serverFS1 := newServerFS()
	serverFS2 := newServerFS()
	handler1 := remotestore.Handler(serverFS1)
	handler2 := remotestore.Handler(serverFS2)

	var srv1, srv2 *httptest.Server
	var targetAddr atomic.Value
	var restarted atomic.Bool
	restartDone := make(chan struct{})

	srv1 = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/file/") &&
			r.URL.Query().Get("path") == "mem.go" &&
			restarted.CompareAndSwap(false, true) {
			// Record the real handler's response, send only the first half
			// with the full Content-Length, and then abruptly close the
			// connection and restart on a new port.
			rec := httptest.NewRecorder()
			handler1.ServeHTTP(rec, r)
			body := rec.Body.Bytes()
			w.Header().Set("Content-Type", rec.Header().Get("Content-Type"))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(rec.Code)
			w.Write(body[:len(body)/2])
			w.(http.Flusher).Flush()
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					conn.Close()
				}
			}
			go func() {
				defer close(restartDone)
				srv1.CloseClientConnections()
				srv1.Close()
				srv2 = httptest.NewServer(handler2)
				t.Cleanup(srv2.Close)
				targetAddr.Store(srv2.Listener.Addr().String())
			}()
			return
		}
		handler1.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		if restarted.Load() {
			<-restartDone
		}
		srv1.Close()
	})
	port1 := srv1.Listener.Addr().String()
	targetAddr.Store(port1)

	dialer := &net.Dialer{}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, targetAddr.Load().(string))
	}

	clientStore := &remotestore.Store{
		BaseURL:          "http://gomodfs.ci.internal",
		Client:           &http.Client{Transport: tr},
		PrefetchInFlight: -1,
	}
	t.Cleanup(func() { clientStore.Close() })

	ctx := t.Context()
	mv := store.ModuleVersion{
		Module:  "go4.org/mem",
		Version: "v0.0.0-20240501181205-ae6ca9944745",
	}

	mh, err := clientStore.GetZipRoot(ctx, mv)
	if err != nil {
		t.Fatalf("GetZipRoot: %v", err)
	}
	// Read one file before the restart so an idle keep-alive connection exists.
	if _, err := clientStore.GetFile(ctx, mh, "LICENSE"); err != nil {
		t.Fatalf("GetFile(LICENSE): %v", err)
	}

	// Reading mem.go triggers the mid-stream kill and restart on a new port.
	gotMem, err := clientStore.GetFile(ctx, mh, "mem.go")
	if err != nil {
		t.Fatalf("GetFile(mem.go) across server restart: %v", err)
	}
	<-restartDone
	if gotAddr := targetAddr.Load().(string); gotAddr == port1 {
		t.Fatalf("restarted server kept the same address %s; want a different port", port1)
	}

	// Compare against the ground-truth file contents from serverFS2.
	mh2, err := serverFS2.GetZipRootOrDownload(ctx, mv)
	if err != nil {
		t.Fatalf("serverFS2.GetZipRootOrDownload: %v", err)
	}
	wantMem, err := serverFS2.GetFileContents(ctx, mv, mh2, "mem.go")
	if err != nil {
		t.Fatalf("serverFS2.GetFileContents: %v", err)
	}
	if !bytes.Equal(gotMem, wantMem) {
		t.Fatalf("GetFile(mem.go) returned %d bytes that differ from ground truth (%d bytes)", len(gotMem), len(wantMem))
	}

	// Subsequent file and metadata reads should also succeed against server 2.
	if _, err := clientStore.GetFile(ctx, mh, "fold.go"); err != nil {
		t.Fatalf("GetFile(fold.go): %v", err)
	}
	if _, err := clientStore.GetModFile(ctx, mv); err != nil {
		t.Fatalf("GetModFile: %v", err)
	}

	if got := clientStore.MetricRetries.Value(); got < 1 {
		t.Errorf("MetricRetries = %d; want at least 1", got)
	}
	if got := clientStore.MetricFailures.Value(); got != 0 {
		t.Errorf("MetricFailures = %d; want 0", got)
	}

	// Verify FS.RegisterMetrics exposes the remotestore metrics in Prometheus.
	reg := prometheus.NewRegistry()
	clientFS := &FS{Store: clientStore, ReadOnly: true}
	clientFS.RegisterMetrics(reg)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("reg.Gather: %v", err)
	}
	found := map[string]float64{}
	for _, mf := range mfs {
		if len(mf.GetMetric()) > 0 && mf.GetMetric()[0].GetCounter() != nil {
			found[mf.GetName()] = mf.GetMetric()[0].GetCounter().GetValue()
		}
	}
	if v, ok := found["gomodfs_remotestore_retries"]; !ok || v < 1 {
		t.Errorf("gomodfs_remotestore_retries = %v (present=%v); want >= 1", v, ok)
	}
	if v, ok := found["gomodfs_remotestore_failures"]; !ok || v != 0 {
		t.Errorf("gomodfs_remotestore_failures = %v (present=%v); want 0", v, ok)
	}
}

// statusTransport returns a fixed HTTP status per host and counts requests.
type statusTransport struct {
	statusByHost map[string]int
	reqs         atomic.Int32
}

func (st *statusTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	st.reqs.Add(1)
	code := st.statusByHost[r.URL.Host]
	if code == 0 {
		code = http.StatusNotFound
	}
	return &http.Response{
		StatusCode: code,
		Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    r,
	}, nil
}

// TestRemoteStoreUpstream404NotRetried tests that when every configured
// upstream module proxy returns 404 or 410, a read-write remotestore server
// answers with HTTP 404 so clients return store.ErrCacheMiss immediately
// without retrying, while a transient 5xx on any proxy still produces HTTP 500
// and triggers client retries.
func TestRemoteStoreUpstream404NotRetried(t *testing.T) {
	mv := store.ModuleVersion{Module: "example.com/no-such-mod", Version: "v1.0.0"}

	t.Run("all-proxies-404-or-410", func(t *testing.T) {
		gs := &gitstore.Storage{GitRepo: testGitDir(t)}
		addStopGitStoreCleanup(t, gs)
		tr := &statusTransport{
			statusByHost: map[string]int{
				"proxy1.example.com": http.StatusNotFound,
				"proxy2.example.com": http.StatusGone,
			},
		}
		serverFS := &FS{
			Store:           gs,
			Client:          &http.Client{Transport: tr},
			ModuleProxyURLs: []string{"https://proxy1.example.com", "https://proxy2.example.com"},
			Logf:            t.Logf,
		}
		ts := httptest.NewServer(remotestore.Handler(serverFS))
		t.Cleanup(ts.Close)

		clientStore := &remotestore.Store{
			BaseURL:          ts.URL,
			PrefetchInFlight: -1,
		}
		t.Cleanup(func() { clientStore.Close() })

		ctx := t.Context()
		if _, err := clientStore.GetZipRoot(ctx, mv); !errors.Is(err, store.ErrCacheMiss) {
			t.Fatalf("GetZipRoot = %v; want store.ErrCacheMiss", err)
		}
		if _, err := clientStore.GetModFile(ctx, mv); !errors.Is(err, store.ErrCacheMiss) {
			t.Fatalf("GetModFile = %v; want store.ErrCacheMiss", err)
		}
		if _, err := clientStore.GetInfoFile(ctx, mv); !errors.Is(err, store.ErrCacheMiss) {
			t.Fatalf("GetInfoFile = %v; want store.ErrCacheMiss", err)
		}
		if got := clientStore.MetricRetries.Value(); got != 0 {
			t.Errorf("MetricRetries = %d; want 0", got)
		}
		if got := clientStore.MetricFailures.Value(); got != 0 {
			t.Errorf("MetricFailures = %d; want 0", got)
		}
		// Each of the 3 calls should try proxy1 and proxy2 once (6 total).
		if got := tr.reqs.Load(); got != 6 {
			t.Errorf("upstream proxy requests = %d; want 6", got)
		}
	})

	t.Run("mixed-404-and-503-retries", func(t *testing.T) {
		gs := &gitstore.Storage{GitRepo: testGitDir(t)}
		addStopGitStoreCleanup(t, gs)
		tr := &statusTransport{
			statusByHost: map[string]int{
				"proxy1.example.com": http.StatusNotFound,
				"proxy2.example.com": http.StatusServiceUnavailable,
			},
		}
		serverFS := &FS{
			Store:           gs,
			Client:          &http.Client{Transport: tr},
			ModuleProxyURLs: []string{"https://proxy1.example.com", "https://proxy2.example.com"},
			Logf:            t.Logf,
		}
		ts := httptest.NewServer(remotestore.Handler(serverFS))
		t.Cleanup(ts.Close)

		clientStore := &remotestore.Store{
			BaseURL:          ts.URL,
			PrefetchInFlight: -1,
		}
		t.Cleanup(func() { clientStore.Close() })

		ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
		defer cancel()
		_, err := clientStore.GetModFile(ctx, mv)
		if err == nil {
			t.Fatal("GetModFile succeeded; want error")
		}
		if errors.Is(err, store.ErrCacheMiss) {
			t.Fatalf("GetModFile = %v; should not be ErrCacheMiss when a proxy returned 503", err)
		}
		if got := clientStore.MetricRetries.Value(); got < 1 {
			t.Errorf("MetricRetries = %d; want at least 1", got)
		}
		if got := clientStore.MetricFailures.Value(); got != 1 {
			t.Errorf("MetricFailures = %d; want 1", got)
		}
	})
}
