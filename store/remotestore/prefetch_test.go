// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package remotestore

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/pierrec/lz4/v4"
	"github.com/tailscale/gomodfs/store"
)

// fakeServer is a store API server for one module version, whose files
// are files, that records which files clients get.
type fakeServer struct {
	t     *testing.T
	mv    store.ModuleVersion
	files map[string]string

	mu   sync.Mutex
	gets []string // paths of file requests, in order
}

func (fs *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, modmapPrefix):
		fmap := make(ModVersionMap)
		for p, c := range fs.files {
			fmap[p] = FileMeta{Size: int64(len(c)), Mode: 0644}
		}
		j, err := json.Marshal(fmap)
		if err != nil {
			fs.t.Error(err)
		}
		var buf bytes.Buffer
		lw := lz4.NewWriter(&buf)
		lw.Write(j)
		lw.Close()
		w.Header().Set("Content-Encoding", "lz4")
		w.Write(buf.Bytes())
	case strings.HasPrefix(r.URL.Path, filePrefix):
		p := r.URL.Query().Get("path")
		fs.mu.Lock()
		fs.gets = append(fs.gets, p)
		fs.mu.Unlock()
		c, ok := fs.files[p]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(c))
	default:
		http.NotFound(w, r)
	}
}

// takeGets returns the sorted paths of the file requests since the last
// call.
func (fs *fakeServer) takeGets() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	g := fs.gets
	fs.gets = nil
	slices.Sort(g)
	return g
}

func newFakeStore(t *testing.T, files map[string]string) (*Store, *fakeServer, store.ModHandle) {
	fs := &fakeServer{
		t:     t,
		mv:    store.ModuleVersion{Module: "example.com/m", Version: "v1.0.0"},
		files: files,
	}
	srv := httptest.NewServer(fs)
	t.Cleanup(srv.Close)
	s := &Store{BaseURL: srv.URL, TempDir: t.TempDir()}
	t.Cleanup(func() { s.Close() })
	mh, err := s.GetZipRoot(t.Context(), fs.mv)
	if err != nil {
		t.Fatal(err)
	}
	return s, fs, mh
}

func TestPrefetchClasses(t *testing.T) {
	files := map[string]string{
		"a.go":            "package a",
		"b.go":            "package a // b",
		"go.mod":          "module example.com/m",
		"sub/c.go":        "package sub",
		"a_test.go":       "package a // test",
		"sub/c_test.go":   "package sub // test",
		"testdata/x.txt":  "x",
		"sub/testdata/y":  "y",
		"big.go":          "package a // " + strings.Repeat("x", maxPrefetchFileSize),
		"sub/big_test.go": "package sub // " + strings.Repeat("x", maxPrefetchFileSize),
	}
	s, fs, mh := newFakeStore(t, files)
	ctx := t.Context()

	get := func(p string) {
		t.Helper()
		got, err := s.GetFile(ctx, mh, p)
		if err != nil {
			t.Fatalf("GetFile(%q): %v", p, err)
		}
		if string(got) != files[p] {
			t.Fatalf("GetFile(%q) = %q; want %q", p, got, files[p])
		}
	}
	wantGets := func(step string, want ...string) {
		t.Helper()
		s.prefetchWG.Wait()
		slices.Sort(want)
		if got := fs.takeGets(); !slices.Equal(got, want) {
			t.Errorf("%s: server got %q; want %q", step, got, want)
		}
	}

	get("a.go")
	wantGets("first non-test file", "a.go", "b.go", "go.mod", "sub/c.go")
	get("b.go")
	get("sub/c.go")
	get("go.mod")
	wantGets("prefetched non-test files")

	get("a_test.go")
	wantGets("first test file", "a_test.go", "sub/c_test.go")
	get("sub/c_test.go")
	wantGets("prefetched test file")

	// Large files and testdata are only fetched when asked for, and
	// asking for them prefetches nothing more.
	for _, p := range []string{"big.go", "sub/big_test.go", "testdata/x.txt", "sub/testdata/y"} {
		get(p)
		wantGets(p, p)
	}

	// Taken prefetches aren't kept: the client caches what it reads.
	get("b.go")
	wantGets("second read of b.go", "b.go")

	if hits, fetches, drops := s.PrefetchStats(); hits != 4 || fetches != 4 || drops != 0 {
		t.Errorf("PrefetchStats = %d hits, %d fetches, %d drops; want 4, 4, 0", hits, fetches, drops)
	}
}

func TestPrefetchDisabled(t *testing.T) {
	s, fs, mh := newFakeStore(t, map[string]string{"a.go": "a", "b.go": "b"})
	s.PrefetchInFlight = -1
	if _, err := s.GetFile(t.Context(), mh, "a.go"); err != nil {
		t.Fatal(err)
	}
	s.prefetchWG.Wait()
	if got := fs.takeGets(); !slices.Equal(got, []string{"a.go"}) {
		t.Errorf("server got %q; want just a.go", got)
	}
}

// TestPrefetchTempFiles tests that prefetched files are held in files in
// the Store's temporary directory, however many there are, until GetFile
// takes them, and that taking them deletes them.
func TestPrefetchTempFiles(t *testing.T) {
	files := map[string]string{"a.go": "a"}
	for _, p := range []string{"b.go", "c.go", "d.go"} {
		files[p] = strings.Repeat(p[:1], 100)
	}
	s, fs, mh := newFakeStore(t, files)
	if _, err := s.GetFile(t.Context(), mh, "a.go"); err != nil {
		t.Fatal(err)
	}
	s.prefetchWG.Wait()
	fs.takeGets()

	tempFiles := func() []string {
		t.Helper()
		ents, err := os.ReadDir(s.tmpDir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		return names
	}
	if got := tempFiles(); len(got) != 3 {
		t.Errorf("temporary files after prefetch = %q; want 3", got)
	}
	if s.prefetchedBytes != 300 {
		t.Errorf("prefetchedBytes = %d; want 300", s.prefetchedBytes)
	}

	for _, p := range []string{"b.go", "c.go", "d.go"} {
		got, err := s.GetFile(t.Context(), mh, p)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != files[p] {
			t.Errorf("GetFile(%q) = %q; want %q", p, got, files[p])
		}
	}
	if got := fs.takeGets(); len(got) != 0 {
		t.Errorf("server got %q for prefetched files; want nothing", got)
	}
	if got := tempFiles(); len(got) != 0 {
		t.Errorf("temporary files after GetFiles = %q; want none", got)
	}
	if s.prefetchedBytes != 0 {
		t.Errorf("prefetchedBytes = %d; want 0", s.prefetchedBytes)
	}
	if hits, fetches, drops := s.PrefetchStats(); hits != 3 || fetches != 3 || drops != 0 {
		t.Errorf("PrefetchStats = %d hits, %d fetches, %d drops; want 3, 3, 0", hits, fetches, drops)
	}

	dir := s.tmpDir
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("after Close, Stat(temporary directory) = %v; want not exist", err)
	}
}

// TestPrefetchTempDirFails tests that prefetched files are dropped if
// they can't be stored, and that GetFile then fetches them itself.
func TestPrefetchTempDirFails(t *testing.T) {
	s, fs, mh := newFakeStore(t, map[string]string{"a.go": "a", "b.go": "b"})
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	s.TempDir = notDir // so making the temporary directory fails
	if _, err := s.GetFile(t.Context(), mh, "a.go"); err != nil {
		t.Fatal(err)
	}
	s.prefetchWG.Wait()
	if _, _, drops := s.PrefetchStats(); drops != 1 {
		t.Errorf("drops = %d; want 1", drops)
	}
	fs.takeGets()
	got, err := s.GetFile(t.Context(), mh, "b.go")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "b" {
		t.Errorf("GetFile(b.go) = %q; want %q", got, "b")
	}
	if got := fs.takeGets(); !slices.Equal(got, []string{"b.go"}) {
		t.Errorf("server got %q; want just b.go", got)
	}
}

// TestPrefetchConcurrentGetFile tests that concurrent GetFile calls during
// a prefetch each get the right contents and the server sends each file
// at most twice: once to a prefetch and maybe once to a GetFile that took
// it from the queue before the prefetch started it.
func TestPrefetchConcurrentGetFile(t *testing.T) {
	files := map[string]string{}
	for i := range 200 {
		p := strings.Repeat("d/", i%5) + "f" + string(rune('a'+i%26)) + strings.Repeat("x", i/26) + ".go"
		files[p] = "contents of " + p
	}
	s, fs, mh := newFakeStore(t, files)
	s.PrefetchInFlight = 8
	paths := slices.Sorted(maps.Keys(files))
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := g; i < len(paths); i += 8 {
				got, err := s.GetFile(t.Context(), mh, paths[i])
				if err != nil {
					t.Error(err)
					return
				}
				if string(got) != files[paths[i]] {
					t.Errorf("GetFile(%q) = %q", paths[i], got)
				}
			}
		})
	}
	wg.Wait()
	s.prefetchWG.Wait()
	counts := map[string]int{}
	for _, p := range fs.takeGets() {
		counts[p]++
	}
	for p, n := range counts {
		if n > 2 {
			t.Errorf("server sent %q %d times", p, n)
		}
	}
	if len(counts) != len(files) {
		t.Errorf("server sent %d distinct files; want %d", len(counts), len(files))
	}
}

func TestPickPrefetch(t *testing.T) {
	files := ModVersionMap{}
	for _, p := range []string{
		"a.go", "z.go",
		"x/a.go", "x/b.go", "x/sub/c.go", "x/sub/deep/d.go", "x/z.go",
		"xy/e.go", // shares a prefix with x but isn't under it
		"y/f.go",
	} {
		files[p] = FileMeta{Size: 10}
	}
	sorted := slices.Sorted(maps.Keys(files))
	tests := []struct {
		name     string
		skip     string
		queued   []string
		maxFiles int
		maxBytes int64
		want     []string
	}{
		{
			name: "dir_then_under_then_rest",
			skip: "x/b.go", maxFiles: 100, maxBytes: 1000,
			want: []string{"x/a.go", "x/z.go", "x/sub/c.go", "x/sub/deep/d.go", "a.go", "xy/e.go", "y/f.go", "z.go"},
		},
		{
			name: "root",
			skip: "a.go", maxFiles: 100, maxBytes: 1000,
			want: []string{"z.go", "x/a.go", "x/b.go", "x/sub/c.go", "x/sub/deep/d.go", "x/z.go", "xy/e.go", "y/f.go"},
		},
		{
			name: "max_files",
			skip: "x/b.go", maxFiles: 3, maxBytes: 1000,
			want: []string{"x/a.go", "x/z.go", "x/sub/c.go"},
		},
		{
			name: "max_bytes",
			skip: "x/b.go", maxFiles: 100, maxBytes: 25,
			want: []string{"x/a.go", "x/z.go"},
		},
		{
			name: "skips_queued",
			skip: "x/b.go", queued: []string{"x/a.go", "x/sub/c.go", "a.go"}, maxFiles: 3, maxBytes: 1000,
			want: []string{"x/z.go", "x/sub/deep/d.go", "xy/e.go"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			queued := map[string]bool{}
			for _, p := range tt.queued {
				queued[p] = true
			}
			got := pickPrefetch(sorted, files, queued, tt.skip, tt.maxFiles, tt.maxBytes)
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %q; want %q", got, tt.want)
			}
		})
	}
}

// TestPrefetchBudget tests that a GetFile prefetches only its budget's
// worth of a big module, and that a GetFile that no prefetch served
// prefetches more, skipping what's already been fetched.
func TestPrefetchBudget(t *testing.T) {
	files := map[string]string{}
	for d := range 4 {
		for f := range 10 {
			p := string(rune('a'+d)) + "/f" + strconv.Itoa(f) + ".go"
			files[p] = "contents of " + p
		}
	}
	s, fs, mh := newFakeStore(t, files)
	s.prefetchBudgetFiles = 15
	get := func(p string) {
		t.Helper()
		if _, err := s.GetFile(t.Context(), mh, p); err != nil {
			t.Fatal(err)
		}
		s.prefetchWG.Wait()
	}

	get("b/f0.go")
	gets := fs.takeGets()
	if len(gets) != 16 {
		t.Fatalf("first GetFile: server sent %d files; want 16 (it and a budget of 15): %q", len(gets), gets)
	}
	// All of b's other files come first, then the rest in path order.
	for f := 1; f < 10; f++ {
		if p := "b/f" + strconv.Itoa(f) + ".go"; !slices.Contains(gets, p) {
			t.Errorf("first GetFile didn't prefetch %s", p)
		}
	}
	for _, p := range gets {
		if !strings.HasPrefix(p, "a/") && !strings.HasPrefix(p, "b/") {
			t.Errorf("first GetFile prefetched %s before all of a/", p)
		}
	}

	// d/ wasn't prefetched; reading it fetches it and prefetches the rest.
	get("d/f0.go")
	gets = fs.takeGets()
	if len(gets) != 16 {
		t.Fatalf("second GetFile: server sent %d files; want 16: %q", len(gets), gets)
	}
	for _, p := range gets {
		if strings.HasPrefix(p, "b/") {
			t.Errorf("second GetFile fetched %s again", p)
		}
	}

	// Two budgets' worth, and nothing yet read from them.
	if hits, fetches, _ := s.PrefetchStats(); fetches != 30 || hits != 0 {
		t.Errorf("PrefetchStats = %d hits, %d fetches; want 0, 30", hits, fetches)
	}
}
