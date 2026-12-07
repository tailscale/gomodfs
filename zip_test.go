// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package gomodfs

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tailscale/gomodfs/store"
	"github.com/tailscale/gomodfs/store/gitstore"
	"github.com/tailscale/gomodfs/store/remotestore"
	"golang.org/x/mod/sumdb/dirhash"
)

// checkZipHash checks that the synthetic zip for mv hashes to the
// contents of its .ziphash file, as "go mod verify" requires.
func checkZipHash(t *testing.T, fs *FS, mv store.ModuleVersion) {
	t.Helper()
	ctx := t.Context()
	archive, err := fs.getZipArchive(ctx, mv)
	if err != nil {
		t.Fatalf("getZipArchive(%v): %v", mv, err)
	}
	data, err := io.ReadAll(io.NewSectionReader(archive, 0, archive.Size()))
	if err != nil {
		t.Fatalf("reading zip for %v: %v", mv, err)
	}
	zipPath := filepath.Join(t.TempDir(), "mod.zip")
	if err := os.WriteFile(zipPath, data, 0644); err != nil {
		t.Fatal(err)
	}
	got, err := dirhash.HashZip(zipPath, dirhash.DefaultHash)
	if err != nil {
		t.Fatalf("HashZip(%v): %v", mv, err)
	}
	want, err := fs.getZiphash(ctx, mv)
	if err != nil {
		t.Fatalf("getZiphash(%v): %v", mv, err)
	}
	if got != string(want) {
		t.Errorf("synthetic zip for %v has hash %q; want %q", mv, got, want)
	}
}

// memTransport is an http.RoundTripper that serves GET requests from
// a map of URL to response body.
type memTransport map[string][]byte

func (m memTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body, ok := m[r.URL.String()]
	if !ok || r.Method != "GET" {
		return nil, fmt.Errorf("unexpected test request: %s %s", r.Method, r.URL)
	}
	return &http.Response{
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		StatusCode:    http.StatusOK,
	}, nil
}

func TestToolchainZipHash(t *testing.T) {
	mv := store.ModuleVersion{
		Module:  toolchainModule,
		Version: "v0.0.1-go1.99.0.linux-amd64",
	}
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	for name, contents := range map[string]string{
		"src/_go.mod":      "module std\n",
		"src/cmd/_go.mod":  "module cmd\n",
		"src/fmt/print.go": "package fmt\n",
		"bin/go":           "fake go binary\n",
	} {
		w, err := zw.Create(mv.Module + "@" + mv.Version + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, contents)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	base := "https://proxy.golang.org/golang.org/toolchain/@v/" + mv.Version
	st := &gitstore.Storage{GitRepo: testGitDir(t)}
	addStopGitStoreCleanup(t, st)
	fs := &FS{
		Store: st,
		Client: &http.Client{
			Transport: memTransport{
				base + ".zip":  zipBuf.Bytes(),
				base + ".info": []byte(`{"Version":"` + mv.Version + `"}`),
				base + ".mod":  []byte("module golang.org/toolchain\n"),
			},
		},
		Logf: t.Logf,
	}

	// The store has go.mod copies that the original zip doesn't have.
	mh, err := fs.getZipRoot(t.Context(), mv)
	if err != nil {
		t.Fatalf("getZipRoot: %v", err)
	}
	for _, p := range []string{"src/go.mod", "src/cmd/go.mod"} {
		if _, err := st.Stat(t.Context(), mh, p); err != nil {
			t.Fatalf("Stat(%q): %v", p, err)
		}
	}

	// The hash does not agree if the synthetic zip has them.
	checkZipHash(t, fs, mv)
}

// TestZipTooLarge checks that the .zip of a module that is too large for
// ZIP32 does not exist, so that "go mod verify" uses the extracted directory.
func TestZipTooLarge(t *testing.T) {
	mv := store.ModuleVersion{
		Module:  "example.com/many",
		Version: "v1.0.0",
	}
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	for i := range math.MaxUint16 {
		if _, err := zw.Create(fmt.Sprintf("%s@%s/f/%d", mv.Module, mv.Version, i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	base := "https://proxy.golang.org/example.com/many/@v/" + mv.Version
	st := &gitstore.Storage{GitRepo: testGitDir(t)}
	addStopGitStoreCleanup(t, st)
	fs := &FS{
		Store: st,
		Client: &http.Client{
			Transport: memTransport{
				base + ".zip":  zipBuf.Bytes(),
				base + ".info": []byte(`{"Version":"` + mv.Version + `"}`),
				base + ".mod":  []byte("module example.com/many\n"),
			},
		},
		Logf: t.Logf,
	}
	h := fs.NFSHandler().(*NFSHandler)
	if _, err := h.billyFS().Lstat(cdPath(mv, "zip")); !os.IsNotExist(err) {
		t.Errorf("Lstat of .zip: err = %v; want not exist", err)
	}
}

func TestRemoteStoreZipHash(t *testing.T) {
	serverStore := &gitstore.Storage{GitRepo: testGitDir(t)}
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
	clientFS := &FS{
		Store:    clientStore,
		ReadOnly: true,
		Logf:     t.Logf,
	}

	mv := store.ModuleVersion{
		Module:  "go4.org/mem",
		Version: "v0.0.0-20240501181205-ae6ca9944745",
	}
	checkZipHash(t, serverFS, mv)
	checkZipHash(t, clientFS, mv)
}
