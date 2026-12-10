// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package remotestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pierrec/lz4/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/tailscale/gomodfs/store"
	"tailscale.com/net/memnet"
)

// TestDefaultClientReusesConns tests that concurrent requests from a Store
// with the default client reuse connections rather than dialing one per
// request. On Windows, the closed connections otherwise linger in
// TIME_WAIT and exhaust the ephemeral ports.
func TestDefaultClientReusesConns(t *testing.T) {
	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("module example.com/m\n"))
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	s := &Store{BaseURL: srv.URL}
	mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
	const goroutines, reqsEach = 32, 20
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for range reqsEach {
				if _, err := s.GetModFile(context.Background(), mv); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()

	// The initial burst can dial a few spares, as a request waiting for a
	// connection dials even if another one frees up first. Without reuse,
	// it's about one connection per 3 requests.
	const max = 2 * goroutines
	if got := newConns.Load(); got > max {
		t.Errorf("%d requests from %d goroutines dialed %d connections; want at most %d",
			goroutines*reqsEach, goroutines, got, max)
	}
}

// TestMetaFileCache tests that a Store fetches each metadata file from
// the server once, even when asked concurrently, and doesn't cache misses.
func TestMetaFileCache(t *testing.T) {
	var mu sync.Mutex
	reqs := map[string]int{} // URL path -> requests
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs[r.URL.Path]++
		mu.Unlock()
		if strings.Contains(r.URL.Path, "/missing/") {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("contents of " + r.URL.Path))
	}))
	defer srv.Close()

	s := &Store{BaseURL: srv.URL}
	ctx := context.Background()
	mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range 5 {
				mod, err := s.GetModFile(ctx, mv)
				if err != nil {
					t.Error(err)
					return
				}
				if want := "contents of " + metaPrefix + "example.com/m/@v/v1.0.0.mod"; string(mod) != want {
					t.Errorf("GetModFile = %q; want %q", mod, want)
				}
				if _, err := s.GetInfoFile(ctx, mv); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()

	missing := store.ModuleVersion{Module: "example.com/missing", Version: "v1.0.0"}
	for range 2 {
		if _, err := s.GetModFile(ctx, missing); !errors.Is(err, store.ErrCacheMiss) {
			t.Errorf("GetModFile(missing) error = %v; want ErrCacheMiss", err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	want := map[string]int{
		metaPrefix + "example.com/m/@v/v1.0.0.mod":       1,
		metaPrefix + "example.com/m/@v/v1.0.0.info":      1,
		metaPrefix + "example.com/missing/@v/v1.0.0.mod": 2,
	}
	if !maps.Equal(reqs, want) {
		t.Errorf("server requests = %v; want %v", reqs, want)
	}
}

func TestBuildDirMap(t *testing.T) {
	tests := []struct {
		name  string
		files ModVersionMap
		// wantDirs maps dir path to expected entries (sorted by name).
		wantDirs map[string][]store.Dirent
	}{
		{
			name:     "empty",
			files:    ModVersionMap{},
			wantDirs: map[string][]store.Dirent{},
		},
		{
			name: "root-file", // single file, no subdirectories
			files: ModVersionMap{
				"README.md": {Size: 100, Mode: 0644},
			},
			wantDirs: map[string][]store.Dirent{
				"": {{Name: "README.md", Mode: 0644, Size: 100}},
			},
		},
		{
			name: "deep-single", // a/b/c/d.txt; intermediates must all appear
			files: ModVersionMap{
				"a/b/c/d.txt": {Size: 42, Mode: 0644},
			},
			wantDirs: map[string][]store.Dirent{
				"":      {{Name: "a", Mode: fs.ModeDir}},
				"a":     {{Name: "b", Mode: fs.ModeDir}},
				"a/b":   {{Name: "c", Mode: fs.ModeDir}},
				"a/b/c": {{Name: "d.txt", Mode: 0644, Size: 42}},
			},
		},
		{
			name: "shared-prefix", // a/b/c/d.txt + a/b/file.txt share a/b
			files: ModVersionMap{
				"a/b/c/d.txt":  {Size: 42, Mode: 0644},
				"a/b/file.txt": {Size: 99, Mode: 0755},
			},
			wantDirs: map[string][]store.Dirent{
				"": {{Name: "a", Mode: fs.ModeDir}},
				"a": {
					{Name: "b", Mode: fs.ModeDir},
				},
				"a/b": {
					{Name: "c", Mode: fs.ModeDir},
					{Name: "file.txt", Mode: 0755, Size: 99},
				},
				"a/b/c": {{Name: "d.txt", Mode: 0644, Size: 42}},
			},
		},
		{
			name: "multi-root", // files and dirs at root level
			files: ModVersionMap{
				"cmd/main.go": {Size: 100, Mode: 0644},
				"lib/util.go": {Size: 200, Mode: 0644},
				"README.md":   {Size: 50, Mode: 0644},
			},
			wantDirs: map[string][]store.Dirent{
				"": {
					{Name: "README.md", Mode: 0644, Size: 50},
					{Name: "cmd", Mode: fs.ModeDir},
					{Name: "lib", Mode: fs.ModeDir},
				},
				"cmd": {{Name: "main.go", Mode: 0644, Size: 100}},
				"lib": {{Name: "util.go", Mode: 0644, Size: 200}},
			},
		},
		{
			name: "mixed-depths", // files at every level of a/b/c
			files: ModVersionMap{
				"a/top.go":        {Size: 10, Mode: 0644},
				"a/b/mid.go":      {Size: 20, Mode: 0644},
				"a/b/c/bottom.go": {Size: 30, Mode: 0755},
			},
			wantDirs: map[string][]store.Dirent{
				"": {{Name: "a", Mode: fs.ModeDir}},
				"a": {
					{Name: "b", Mode: fs.ModeDir},
					{Name: "top.go", Mode: 0644, Size: 10},
				},
				"a/b": {
					{Name: "c", Mode: fs.ModeDir},
					{Name: "mid.go", Mode: 0644, Size: 20},
				},
				"a/b/c": {{Name: "bottom.go", Mode: 0755, Size: 30}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildDirMap(tt.files)

			// Check we have exactly the expected directory keys.
			if len(got) != len(tt.wantDirs) {
				t.Errorf("got %d dirs, want %d", len(got), len(tt.wantDirs))
				t.Logf("got dirs: %v", dirKeys(got))
				t.Logf("want dirs: %v", dirKeys(tt.wantDirs))
			}

			for dir, wantEnts := range tt.wantDirs {
				gotEnts, ok := got[dir]
				if !ok {
					t.Errorf("missing directory %q", dir)
					continue
				}
				sortDirents(gotEnts)
				sortDirents(wantEnts)
				if !slices.Equal(gotEnts, wantEnts) {
					t.Errorf("dir %q:\n  got:  %v\n  want: %v", dir, gotEnts, wantEnts)
				}
			}

			for dir := range got {
				if _, ok := tt.wantDirs[dir]; !ok {
					t.Errorf("unexpected directory %q with entries %v", dir, got[dir])
				}
			}
		})
	}
}

func TestAcceptsLZ4(t *testing.T) {
	tests := []struct {
		name   string
		header string
		want   bool
	}{
		{"exact", "lz4", true},
		{"with-gzip", "gzip, lz4", true},
		{"weighted", "gzip;q=0.5, lz4;q=1.0", true},
		{"weighted-space", "lz4 ; q=1.0", true},
		{"missing", "gzip, br", false},
		{"empty", "", false},
		{"upper", "LZ4", true},
		{"mixed-case", "Lz4;q=1", true},
		{"prefix-mismatch", "lz4frame", false}, // not a match
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &http.Request{Header: http.Header{"Accept-Encoding": {tt.header}}}
			if got := acceptsLZ4(r); got != tt.want {
				t.Errorf("acceptsLZ4(%q) = %v, want %v", tt.header, got, tt.want)
			}
		})
	}
}

func sortDirents(d []store.Dirent) {
	slices.SortFunc(d, func(a, b store.Dirent) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
}

func dirKeys(m map[string][]store.Dirent) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// lz4ModMap encodes fmap as LZ4-compressed JSON for test servers.
func lz4ModMap(t *testing.T, fmap ModVersionMap) []byte {
	t.Helper()
	j, err := json.Marshal(fmap)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	lw := lz4.NewWriter(&buf)
	if _, err := lw.Write(j); err != nil {
		t.Fatal(err)
	}
	if err := lw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// hijackAndClose abruptly closes the client TCP connection to simulate a
// transport error or server crash.
func hijackAndClose(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Error("ResponseWriter does not implement http.Hijacker")
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Errorf("Hijack: %v", err)
		return
	}
	conn.Close()
}

// newMemServer starts an httptest.Server backed by an in-memory memnet
// listener so that it can run inside a testing/synctest bubble without OS
// sockets.
func newMemServer(t *testing.T, addr string, h http.Handler, useHTTP2 bool) (*httptest.Server, *memnet.Listener) {
	t.Helper()
	ln := memnet.Listen(addr)
	srv := httptest.NewUnstartedServer(h)
	srv.Listener.Close()
	srv.Listener = ln
	if useHTTP2 {
		srv.EnableHTTP2 = true
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv, ln
}

// newMemClient returns an *http.Client whose transport dials using dial.
// If tlsSrv is non-nil, its TLS client configuration is cloned with a fixed
// certificate verification time so it remains valid under synctest's fake clock.
func newMemClient(t *testing.T, dial func(ctx context.Context, network, addr string) (net.Conn, error), tlsSrv *httptest.Server) *http.Client {
	t.Helper()
	var tr *http.Transport
	if tlsSrv != nil {
		tr = tlsSrv.Client().Transport.(*http.Transport).Clone()
		tr.TLSClientConfig = tr.TLSClientConfig.Clone()
		tr.TLSClientConfig.ServerName = "127.0.0.1"
		tr.TLSClientConfig.Time = func() time.Time {
			return time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		}
	} else {
		tr = &http.Transport{}
	}
	tr.DialContext = dial
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func dialMemListener(ln *memnet.Listener) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		return ln.Dial(ctx, network, ln.Addr().String())
	}
}

func TestRetrySuccessAfter5xxAndTransportErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
		fileBody := "package m\n"
		modBody := "module example.com/m\n"
		infoBody := `{"Version":"v1.0.0"}`
		ziphashBody := "h1:abc123\n"
		modmapBytes := lz4ModMap(t, ModVersionMap{
			"m.go": {Size: int64(len(fileBody)), Mode: 0644},
		})

		var mu sync.Mutex
		attempts := map[string]int{}

		_, ln := newMemServer(t, "store:80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.URL.Path
			mu.Lock()
			attempts[key]++
			n := attempts[key]
			mu.Unlock()

			// Fail the first attempt with a dropped connection and the second with 503.
			if n == 1 {
				hijackAndClose(t, w)
				return
			}
			if n == 2 {
				http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
				return
			}

			switch {
			case strings.HasPrefix(r.URL.Path, modmapPrefix):
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "lz4")
				w.Write(modmapBytes)
			case strings.HasPrefix(r.URL.Path, filePrefix):
				w.Write([]byte(fileBody))
			case strings.HasSuffix(r.URL.Path, ".mod"):
				w.Write([]byte(modBody))
			case strings.HasSuffix(r.URL.Path, ".info"):
				w.Write([]byte(infoBody))
			case strings.HasSuffix(r.URL.Path, ".ziphash"):
				w.Write([]byte(ziphashBody))
			default:
				http.NotFound(w, r)
			}
		}), false)

		s := &Store{
			BaseURL:          "http://gomodfs.ci.internal",
			Client:           newMemClient(t, dialMemListener(ln), nil),
			PrefetchInFlight: -1,
		}
		defer s.Close()

		reg := prometheus.NewRegistry()
		s.RegisterMetrics(reg)

		ctx := t.Context()
		mh, err := s.GetZipRoot(ctx, mv)
		if err != nil {
			t.Fatalf("GetZipRoot: %v", err)
		}
		gotFile, err := s.GetFile(ctx, mh, "m.go")
		if err != nil {
			t.Fatalf("GetFile: %v", err)
		}
		if string(gotFile) != fileBody {
			t.Fatalf("GetFile = %q; want %q", gotFile, fileBody)
		}
		gotMod, err := s.GetModFile(ctx, mv)
		if err != nil {
			t.Fatalf("GetModFile: %v", err)
		}
		if string(gotMod) != modBody {
			t.Fatalf("GetModFile = %q; want %q", gotMod, modBody)
		}
		gotInfo, err := s.GetInfoFile(ctx, mv)
		if err != nil {
			t.Fatalf("GetInfoFile: %v", err)
		}
		if string(gotInfo) != infoBody {
			t.Fatalf("GetInfoFile = %q; want %q", gotInfo, infoBody)
		}
		gotHash, err := s.GetZipHash(ctx, mh)
		if err != nil {
			t.Fatalf("GetZipHash: %v", err)
		}
		if string(gotHash) != ziphashBody {
			t.Fatalf("GetZipHash = %q; want %q", gotHash, ziphashBody)
		}

		// Five endpoints each failed twice and succeeded on the third attempt,
		// so there should be 10 retries and 0 failures.
		if got := s.MetricRetries.Value(); got != 10 {
			t.Errorf("MetricRetries = %d; want 10", got)
		}
		if got := s.MetricFailures.Value(); got != 0 {
			t.Errorf("MetricFailures = %d; want 0", got)
		}

		// Verify that Prometheus exposes the same counters.
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatalf("reg.Gather: %v", err)
		}
		gotProm := map[string]float64{}
		for _, mf := range mfs {
			if len(mf.GetMetric()) > 0 && mf.GetMetric()[0].GetCounter() != nil {
				gotProm[mf.GetName()] = mf.GetMetric()[0].GetCounter().GetValue()
			}
		}
		if gotProm["gomodfs_remotestore_retries"] != 10 {
			t.Errorf("gomodfs_remotestore_retries = %v; want 10", gotProm["gomodfs_remotestore_retries"])
		}
		if gotProm["gomodfs_remotestore_failures"] != 0 {
			t.Errorf("gomodfs_remotestore_failures = %v; want 0", gotProm["gomodfs_remotestore_failures"])
		}
	})
}

func TestRetry404And4xxNotRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
		modmapBytes := lz4ModMap(t, ModVersionMap{
			"missing-on-server.go": {Size: 10, Mode: 0644},
		})

		var reqs atomic.Int64
		_, ln := newMemServer(t, "store:80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqs.Add(1)
			switch {
			case r.URL.Path == modmapPrefix+"example.com/m/@v/v1.0.0":
				w.Header().Set("Content-Encoding", "lz4")
				w.Write(modmapBytes)
			case strings.Contains(r.URL.Path, "badreq"):
				http.Error(w, "bad request", http.StatusBadRequest)
			default:
				http.NotFound(w, r)
			}
		}), false)

		s := &Store{
			BaseURL:          "http://gomodfs.ci.internal",
			Client:           newMemClient(t, dialMemListener(ln), nil),
			PrefetchInFlight: -1,
		}
		defer s.Close()
		ctx := t.Context()

		// Populate the modmap for mv so we can test a 404 on file/.
		mh, err := s.GetZipRoot(ctx, mv)
		if err != nil {
			t.Fatalf("GetZipRoot: %v", err)
		}
		reqs.Store(0)

		// 404 on modmap/ must return ErrCacheMiss without retrying.
		missingMV := store.ModuleVersion{Module: "example.com/missing", Version: "v1.0.0"}
		if _, err := s.GetZipRoot(ctx, missingMV); !errors.Is(err, store.ErrCacheMiss) {
			t.Fatalf("GetZipRoot(missing) = %v; want store.ErrCacheMiss", err)
		}
		// 404 on meta/ must return ErrCacheMiss without retrying.
		if _, err := s.GetModFile(ctx, missingMV); !errors.Is(err, store.ErrCacheMiss) {
			t.Fatalf("GetModFile(missing) = %v; want store.ErrCacheMiss", err)
		}
		// 404 on file/ must return os.ErrNotExist without retrying.
		if _, err := s.GetFile(ctx, mh, "missing-on-server.go"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("GetFile(404) = %v; want os.ErrNotExist", err)
		}
		if got := reqs.Load(); got != 3 {
			t.Errorf("404 requests hit server %d times; want 3", got)
		}
		if got := s.MetricRetries.Value(); got != 0 {
			t.Errorf("MetricRetries after 404s = %d; want 0", got)
		}
		if got := s.MetricFailures.Value(); got != 0 {
			t.Errorf("MetricFailures after 404s = %d; want 0", got)
		}

		// 400 Bad Request must not be retried, and counts as a failure.
		badMV := store.ModuleVersion{Module: "example.com/badreq", Version: "v1.0.0"}
		if _, err := s.GetModFile(ctx, badMV); err == nil {
			t.Fatal("GetModFile(badreq) succeeded; want error")
		}
		if got := reqs.Load(); got != 4 {
			t.Errorf("requests after 400 = %d; want 4", got)
		}
		if got := s.MetricRetries.Value(); got != 0 {
			t.Errorf("MetricRetries after 400 = %d; want 0", got)
		}
		if got := s.MetricFailures.Value(); got != 1 {
			t.Errorf("MetricFailures after 400 = %d; want 1", got)
		}
	})
}

func TestRetryMidStreamDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
		wantFile := strings.Repeat("0123456789abcdef", 4096) // 64 KiB
		modmapBytes := lz4ModMap(t, ModVersionMap{
			"big.txt": {Size: int64(len(wantFile)), Mode: 0644},
		})

		var modmapCalls, fileCalls atomic.Int32
		_, ln := newMemServer(t, "store:80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, modmapPrefix):
				if modmapCalls.Add(1) == 1 {
					// Write headers and partial body, then kill the TCP connection.
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Content-Encoding", "lz4")
					w.Header().Set("Content-Length", strconv.Itoa(len(modmapBytes)))
					w.Write(modmapBytes[:min(8, len(modmapBytes))])
					w.(http.Flusher).Flush()
					hijackAndClose(t, w)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "lz4")
				w.Write(modmapBytes)
			case strings.HasPrefix(r.URL.Path, filePrefix):
				if fileCalls.Add(1) == 1 {
					w.Header().Set("Content-Length", strconv.Itoa(len(wantFile)))
					w.Write([]byte(wantFile[:128]))
					w.(http.Flusher).Flush()
					hijackAndClose(t, w)
					return
				}
				w.Write([]byte(wantFile))
			default:
				http.NotFound(w, r)
			}
		}), false)

		s := &Store{
			BaseURL:          "http://gomodfs.ci.internal",
			Client:           newMemClient(t, dialMemListener(ln), nil),
			PrefetchInFlight: -1,
		}
		defer s.Close()

		ctx := t.Context()
		mh, err := s.GetZipRoot(ctx, mv)
		if err != nil {
			t.Fatalf("GetZipRoot: %v", err)
		}
		got, err := s.GetFile(ctx, mh, "big.txt")
		if err != nil {
			t.Fatalf("GetFile: %v", err)
		}
		if string(got) != wantFile {
			t.Fatalf("GetFile returned %d bytes; want %d bytes matching wantFile", len(got), len(wantFile))
		}
		if got := s.MetricRetries.Value(); got != 2 {
			t.Errorf("MetricRetries = %d; want 2", got)
		}
		if got := s.MetricFailures.Value(); got != 0 {
			t.Errorf("MetricFailures = %d; want 0", got)
		}
	})
}

func TestRetryFailoverNewConnAndDNS(t *testing.T) {
	for _, useHTTP2 := range []bool{false, true} {
		name := "http1"
		if useHTTP2 {
			name = "http2"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var failA atomic.Bool
				var hitsA, hitsB atomic.Int32

				handlerA := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hitsA.Add(1)
					if failA.Load() {
						// Return an empty 503 so HTTP/1.1 would keep the connection
						// alive if the client did not evict idle connections.
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.Write([]byte("from-A:" + r.URL.Path))
				})
				handlerB := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hitsB.Add(1)
					w.Write([]byte("from-B:" + r.URL.Path))
				})

				srvA, lnA := newMemServer(t, "replica-a:80", handlerA, useHTTP2)
				_, lnB := newMemServer(t, "replica-b:80", handlerB, useHTTP2)

				var targetLn atomic.Pointer[memnet.Listener]
				targetLn.Store(lnA)

				var dialCount atomic.Int32
				dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
					dialCount.Add(1)
					ln := targetLn.Load()
					return ln.Dial(ctx, network, ln.Addr().String())
				}

				baseURL := "http://gomodfs.ci.internal"
				var tlsSrv *httptest.Server
				if useHTTP2 {
					baseURL = "https://gomodfs.ci.internal"
					tlsSrv = srvA
				}

				s := &Store{
					BaseURL:          baseURL,
					Client:           newMemClient(t, dial, tlsSrv),
					PrefetchInFlight: -1,
				}
				defer s.Close()

				ctx := t.Context()
				mv1 := store.ModuleVersion{Module: "example.com/m1", Version: "v1.0.0"}
				got1, err := s.GetModFile(ctx, mv1)
				if err != nil {
					t.Fatalf("first GetModFile: %v", err)
				}
				if !strings.HasPrefix(string(got1), "from-A:") {
					t.Fatalf("first GetModFile = %q; want from-A", got1)
				}

				// Switch replica A to return 503 and update DNS to point to replica B.
				// The connection to replica A is still open and idle in the pool.
				failA.Store(true)
				targetLn.Store(lnB)

				mv2 := store.ModuleVersion{Module: "example.com/m2", Version: "v1.0.0"}
				got2, err := s.GetModFile(ctx, mv2)
				if err != nil {
					t.Fatalf("second GetModFile after failover: %v", err)
				}
				if !strings.HasPrefix(string(got2), "from-B:") {
					t.Fatalf("second GetModFile = %q; want from-B", got2)
				}
				if hitsB.Load() != 1 {
					t.Errorf("replica B hits = %d; want 1", hitsB.Load())
				}
				if dialCount.Load() < 2 {
					t.Errorf("dialCount = %d; want at least 2 (fresh dial on retry)", dialCount.Load())
				}
				if s.MetricRetries.Value() < 1 {
					t.Errorf("MetricRetries = %d; want at least 1", s.MetricRetries.Value())
				}
				if s.MetricFailures.Value() != 0 {
					t.Errorf("MetricFailures = %d; want 0", s.MetricFailures.Value())
				}
			})
		})
	}
}

func TestRetryPerAttemptTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Server A hangs until the test finishes; server B responds immediately.
		releaseHang := make(chan struct{})

		_, lnA := newMemServer(t, "replica-a:80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-releaseHang:
			}
		}), false)
		_, lnB := newMemServer(t, "replica-b:80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("module example.com/m\n"))
		}), false)
		t.Cleanup(func() { close(releaseHang) })

		var dials atomic.Int32
		dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
			if dials.Add(1) == 1 {
				return lnA.Dial(ctx, network, lnA.Addr().String())
			}
			return lnB.Dial(ctx, network, lnB.Addr().String())
		}

		// Exercise the default 15s AttemptTimeout under synctest's fake clock.
		s := &Store{
			BaseURL:          "http://gomodfs.ci.internal",
			Client:           newMemClient(t, dial, nil),
			PrefetchInFlight: -1,
		}
		defer s.Close()

		start := time.Now()
		mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
		got, err := s.GetModFile(t.Context(), mv)
		if err != nil {
			t.Fatalf("GetModFile: %v", err)
		}
		if string(got) != "module example.com/m\n" {
			t.Fatalf("GetModFile = %q; want module example.com/m", got)
		}
		if elapsed := time.Since(start); elapsed < defaultAttemptTimeout {
			t.Errorf("elapsed = %v; want at least %v", elapsed, defaultAttemptTimeout)
		}
		if s.MetricRetries.Value() != 1 {
			t.Errorf("MetricRetries = %d; want 1", s.MetricRetries.Value())
		}
		if s.MetricFailures.Value() != 0 {
			t.Errorf("MetricFailures = %d; want 0", s.MetricFailures.Value())
		}
	})
}

func TestRetryStopsOnContextDone(t *testing.T) {
	t.Run("ctx_deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var hits atomic.Int32
			_, ln := newMemServer(t, "store:80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				http.Error(w, "down", http.StatusServiceUnavailable)
			}), false)

			s := &Store{
				BaseURL:          "http://gomodfs.ci.internal",
				Client:           newMemClient(t, dialMemListener(ln), nil),
				PrefetchInFlight: -1,
			}
			defer s.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
			_, err := s.GetModFile(ctx, mv)
			if err == nil {
				t.Fatal("GetModFile succeeded; want error")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("GetModFile error = %v; want context.DeadlineExceeded", err)
			}
			if hits.Load() < 5 {
				t.Errorf("server hits = %d; want at least 5 attempts over 10s", hits.Load())
			}
			if s.MetricRetries.Value() < 4 {
				t.Errorf("MetricRetries = %d; want at least 4", s.MetricRetries.Value())
			}
			if s.MetricFailures.Value() != 1 {
				t.Errorf("MetricFailures = %d; want 1", s.MetricFailures.Value())
			}
		})
	})

	t.Run("default_retry_timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var hits atomic.Int32
			_, ln := newMemServer(t, "store:80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				http.Error(w, "down", http.StatusServiceUnavailable)
			}), false)

			s := &Store{
				BaseURL:          "http://gomodfs.ci.internal",
				Client:           newMemClient(t, dialMemListener(ln), nil),
				PrefetchInFlight: -1,
			}
			defer s.Close()

			start := time.Now()
			mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
			_, err := s.GetModFile(t.Context(), mv)
			if err == nil {
				t.Fatal("GetModFile succeeded; want error")
			}
			if !strings.Contains(err.Error(), "503") {
				t.Errorf("GetModFile error = %v; want 503 status", err)
			}
			if elapsed := time.Since(start); elapsed != defaultRetryTimeout {
				t.Errorf("elapsed = %v; want %v", elapsed, defaultRetryTimeout)
			}
			if hits.Load() < 10 {
				t.Errorf("server hits = %d; want at least 10 attempts over 60s", hits.Load())
			}
			if s.MetricFailures.Value() != 1 {
				t.Errorf("MetricFailures = %d; want 1", s.MetricFailures.Value())
			}
		})
	})
}

func TestPrefetchDoesNotRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
		modmapBytes := lz4ModMap(t, ModVersionMap{
			"a.go": {Size: 9, Mode: 0644},
			"b.go": {Size: 9, Mode: 0644},
		})

		var bCalls atomic.Int32
		var allowB atomic.Bool
		_, ln := newMemServer(t, "store:80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasPrefix(r.URL.Path, modmapPrefix):
				w.Header().Set("Content-Encoding", "lz4")
				w.Write(modmapBytes)
			case strings.HasPrefix(r.URL.Path, filePrefix):
				p := r.URL.Query().Get("path")
				if p == "b.go" {
					n := bCalls.Add(1)
					if !allowB.Load() || n == 2 {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					w.Write([]byte("package b"))
					return
				}
				w.Write([]byte("package a"))
			default:
				http.NotFound(w, r)
			}
		}), false)

		s := &Store{
			BaseURL: "http://gomodfs.ci.internal",
			Client:  newMemClient(t, dialMemListener(ln), nil),
		}
		defer s.Close()

		ctx := t.Context()
		mh, err := s.GetZipRoot(ctx, mv)
		if err != nil {
			t.Fatalf("GetZipRoot: %v", err)
		}
		if _, err := s.GetFile(ctx, mh, "a.go"); err != nil {
			t.Fatalf("GetFile(a.go): %v", err)
		}
		s.prefetchWG.Wait()

		// The background prefetch of b.go must make only one attempt and must not
		// count toward foreground retry or failure metrics.
		if got := bCalls.Load(); got != 1 {
			t.Errorf("prefetch calls for b.go = %d; want 1", got)
		}
		if got := s.MetricRetries.Value(); got != 0 {
			t.Errorf("MetricRetries after prefetch failure = %d; want 0", got)
		}
		if got := s.MetricFailures.Value(); got != 0 {
			t.Errorf("MetricFailures after prefetch failure = %d; want 0", got)
		}

		// A foreground GetFile of b.go fails once more (call 2) and retries (call 3).
		allowB.Store(true)
		got, err := s.GetFile(ctx, mh, "b.go")
		if err != nil {
			t.Fatalf("GetFile(b.go): %v", err)
		}
		if string(got) != "package b" {
			t.Fatalf("GetFile(b.go) = %q; want %q", got, "package b")
		}
		if got := s.MetricRetries.Value(); got != 1 {
			t.Errorf("MetricRetries after foreground retry = %d; want 1", got)
		}
		if got := s.MetricFailures.Value(); got != 0 {
			t.Errorf("MetricFailures = %d; want 0", got)
		}
	})
}

// blackholeConn wraps a net.Conn so that once blackholed is set, Read blocks
// silently and Write silently drops outbound bytes (matching a vanished pod IP
// that drops packets with no FIN or RST while the local kernel accepts small
// writes into its TCP send buffer) until the connection or release is closed.
type blackholeConn struct {
	net.Conn
	blackholed *atomic.Bool
	release    <-chan struct{}

	closeOnce sync.Once
	closed    chan struct{}
}

func newBlackholeConn(c net.Conn, blackholed *atomic.Bool, release <-chan struct{}) *blackholeConn {
	return &blackholeConn{
		Conn:       c,
		blackholed: blackholed,
		release:    release,
		closed:     make(chan struct{}),
	}
}

func (c *blackholeConn) Read(p []byte) (int, error) {
	if c.blackholed.Load() {
		select {
		case <-c.closed:
			return 0, net.ErrClosed
		case <-c.release:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Read(p)
}

func (c *blackholeConn) Write(p []byte) (int, error) {
	if c.blackholed.Load() {
		select {
		case <-c.closed:
			return 0, net.ErrClosed
		default:
			// Silently drop outbound bytes, matching a real TCP socket writing
			// into the kernel send buffer for a vanished/blackholed remote IP.
			return len(p), nil
		}
	}
	return c.Conn.Write(p)
}

func (c *blackholeConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestRetryBlackholedIPMidTransfer tests failover when a replica's IP silently
// blackholes packets (no FIN or RST, such as an EKS pod changing IPs) mid-body
// or during TCP dial, over both HTTP/1.1 and HTTP/2.
func TestRetryBlackholedIPMidTransfer(t *testing.T) {
	mv := store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"}
	wantBig := strings.Repeat("0123456789abcdef", 4096) // 64 KiB
	wantNext := "package next\n"
	modmapBytes := lz4ModMap(t, ModVersionMap{
		"big.txt":  {Size: int64(len(wantBig)), Mode: 0644},
		"next.txt": {Size: int64(len(wantNext)), Mode: 0644},
	})

	for _, useHTTP2 := range []bool{false, true} {
		name := "http1"
		if useHTTP2 {
			name = "http2"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var blackholed atomic.Bool
				release := make(chan struct{})

				var targetLn atomic.Pointer[memnet.Listener]
				var lnA, lnB *memnet.Listener

				handlerA := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasPrefix(r.URL.Path, modmapPrefix):
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Content-Encoding", "lz4")
						w.Write(modmapBytes)
					case strings.HasPrefix(r.URL.Path, filePrefix) && r.URL.Query().Get("path") == "big.txt":
						// Send headers and partial body, then blackhole the old IP
						// and update DNS to replica B without sending FIN or RST.
						w.Header().Set("Content-Length", strconv.Itoa(len(wantBig)))
						w.Write([]byte(wantBig[:256]))
						w.(http.Flusher).Flush()
						blackholed.Store(true)
						targetLn.Store(lnB)
						<-release
					default:
						http.NotFound(w, r)
					}
				})

				var hitsB atomic.Int32
				handlerB := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hitsB.Add(1)
					switch {
					case strings.HasPrefix(r.URL.Path, modmapPrefix):
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("Content-Encoding", "lz4")
						w.Write(modmapBytes)
					case strings.HasPrefix(r.URL.Path, filePrefix):
						switch r.URL.Query().Get("path") {
						case "big.txt":
							w.Write([]byte(wantBig))
						case "next.txt":
							w.Write([]byte(wantNext))
						default:
							http.NotFound(w, r)
						}
					default:
						http.NotFound(w, r)
					}
				})

				var srvA *httptest.Server
				srvA, lnA = newMemServer(t, "replica-a:80", handlerA, useHTTP2)
				_, lnB = newMemServer(t, "replica-b:80", handlerB, useHTTP2)
				// Close release before srvA's cleanup runs so blocked handlers exit.
				t.Cleanup(func() { close(release) })

				targetLn.Store(lnA)

				dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
					ln := targetLn.Load()
					conn, err := ln.Dial(ctx, network, ln.Addr().String())
					if err != nil {
						return nil, err
					}
					if ln == lnA {
						return newBlackholeConn(conn, &blackholed, release), nil
					}
					return conn, nil
				}

				baseURL := "http://gomodfs.ci.internal"
				var tlsSrv *httptest.Server
				if useHTTP2 {
					baseURL = "https://gomodfs.ci.internal"
					tlsSrv = srvA
				}

				// Exercise the default 15s AttemptTimeout under synctest's fake clock.
				s := &Store{
					BaseURL:          baseURL,
					Client:           newMemClient(t, dial, tlsSrv),
					PrefetchInFlight: -1,
				}
				defer s.Close()

				ctx := t.Context()
				// Warm the connection pool to replica A.
				mh, err := s.GetZipRoot(ctx, mv)
				if err != nil {
					t.Fatalf("GetZipRoot: %v", err)
				}

				// Reading big.txt stalls mid-body when replica A's IP blackholes,
				// times out via the default AttemptTimeout, and retries on replica B.
				start := time.Now()
				gotBig, err := s.GetFile(ctx, mh, "big.txt")
				if err != nil {
					t.Fatalf("GetFile(big.txt) across blackhole: %v", err)
				}
				if string(gotBig) != wantBig {
					t.Fatalf("GetFile(big.txt) returned %d bytes; want %d matching wantBig", len(gotBig), len(wantBig))
				}
				if elapsed := time.Since(start); elapsed < defaultAttemptTimeout {
					t.Errorf("big.txt elapsed = %v; want at least %v", elapsed, defaultAttemptTimeout)
				}

				retriesAfterBig := s.MetricRetries.Value()
				if retriesAfterBig != 1 {
					t.Errorf("MetricRetries after big.txt = %d; want 1", retriesAfterBig)
				}

				// A subsequent request should go straight to replica B without
				// hitting the blackholed connection again.
				gotNext, err := s.GetFile(ctx, mh, "next.txt")
				if err != nil {
					t.Fatalf("GetFile(next.txt) after failover: %v", err)
				}
				if string(gotNext) != wantNext {
					t.Fatalf("GetFile(next.txt) = %q; want %q", gotNext, wantNext)
				}

				if hitsB.Load() != 2 {
					t.Errorf("replica B hits = %d; want 2", hitsB.Load())
				}
				if got := s.MetricRetries.Value(); got != retriesAfterBig {
					t.Errorf("MetricRetries after next.txt = %d; want %d (no retry needed)", got, retriesAfterBig)
				}
				if s.MetricFailures.Value() != 0 {
					t.Errorf("MetricFailures = %d; want 0", s.MetricFailures.Value())
				}
			})
		})
	}

	t.Run("blackholed_dial", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, lnB := newMemServer(t, "replica-b:80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("module example.com/m\n"))
			}), false)

			var dials atomic.Int32
			dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
				if dials.Add(1) == 1 {
					// Simulate TCP SYN packets silently dropped by a vanished IP.
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return lnB.Dial(ctx, network, lnB.Addr().String())
			}

			s := &Store{
				BaseURL:          "http://gomodfs.ci.internal",
				Client:           newMemClient(t, dial, nil),
				PrefetchInFlight: -1,
			}
			defer s.Close()

			start := time.Now()
			got, err := s.GetModFile(t.Context(), mv)
			if err != nil {
				t.Fatalf("GetModFile across blackholed dial: %v", err)
			}
			if string(got) != "module example.com/m\n" {
				t.Fatalf("GetModFile = %q; want module example.com/m", got)
			}
			if elapsed := time.Since(start); elapsed < defaultAttemptTimeout {
				t.Errorf("elapsed = %v; want at least %v", elapsed, defaultAttemptTimeout)
			}
			if s.MetricRetries.Value() != 1 {
				t.Errorf("MetricRetries = %d; want 1", s.MetricRetries.Value())
			}
			if s.MetricFailures.Value() != 0 {
				t.Errorf("MetricFailures = %d; want 0", s.MetricFailures.Value())
			}
		})
	})
}
