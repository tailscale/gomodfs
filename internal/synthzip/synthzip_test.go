// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package synthzip

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"testing"
)

func TestByteForByteAgainstStdLib(t *testing.T) {
	cases := []struct {
		name  string
		files map[string][]byte
	}{
		{"empty_archive", nil},
		{"mixed", map[string][]byte{
			"empty.txt":          nil,
			"dir/":               nil,
			"a/b/c/d.txt":        []byte("deep"),
			"testdata/日本.txt":    []byte("utf-8"),
			"bin":                {0x00, 0x01, 0xff, 0xfe, 0x80, 0x7f},
			"big.bin":            bytes.Repeat([]byte("abcdefghij"), 10000),
			"example.com/m/x.go": []byte("package m\n"),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestArchive(t, tc.files)

			// Build a reference zip using archive/zip with the same files in
			// the same order as the synthetic archive.
			var ref bytes.Buffer
			zw := zip.NewWriter(&ref)
			for _, f := range a.files {
				hdr := &zip.FileHeader{
					Name:               f.Name,
					Method:             zip.Store,
					CompressedSize64:   uint64(f.Size),
					UncompressedSize64: uint64(f.Size),
					CreatorVersion:     0x0314, // Unix, 2.0
					ReaderVersion:      20,     // 2.0
					ExternalAttrs:      0o644 << 16,
					ModifiedTime:       0,      // 00:00:00
					ModifiedDate:       0x0021, // 1980-01-01
				}
				if valid, require := detectUTF8(f.Name); valid && require {
					// zip.Writer.CreateHeader sets this flag, but CreateRaw
					// does not. TestUTF8Flag compares the flag with
					// CreateHeader.
					hdr.Flags = 0x800
				}
				w, err := zw.CreateRaw(hdr)
				if err != nil {
					t.Fatalf("CreateRaw(%q): %v", f.Name, err)
				}
				if _, err := w.Write(tc.files[f.Name]); err != nil {
					t.Fatalf("Write(%q): %v", f.Name, err)
				}
			}
			if err := zw.Close(); err != nil {
				t.Fatalf("zip.Writer.Close: %v", err)
			}

			got := readAll(t, a)
			want := ref.Bytes()
			if !bytes.Equal(got, want) {
				t.Errorf("synthetic zip (%d bytes) differs from stdlib zip (%d bytes)", len(got), len(want))
				for i := range min(len(want), len(got)) {
					if got[i] != want[i] {
						t.Errorf("first difference at byte %d: got %#02x, want %#02x", i, got[i], want[i])
						break
					}
				}
			}
		})
	}
}

// TestPartialReads verifies that reading the zip in small chunks via
// repeated ReadAt calls produces the same result as a single full read.
func TestPartialReads(t *testing.T) {
	a := newTestArchive(t, map[string][]byte{
		"a.txt": []byte("hello world"),
		"b.txt": []byte("goodbye world, this is a longer file to ensure we span regions"),
		"c.txt": bytes.Repeat([]byte("x"), 1000),
	})
	full := readAll(t, a)
	for _, chunkSize := range []int64{1, 7, 64} {
		var got []byte
		for off := int64(0); off < a.Size(); off += chunkSize {
			buf := make([]byte, min(chunkSize, a.Size()-off))
			if _, err := a.ReadAt(buf, off); err != nil && err != io.EOF {
				t.Fatalf("ReadAt(off=%d, len=%d): %v", off, len(buf), err)
			}
			got = append(got, buf...)
		}
		if !bytes.Equal(got, full) {
			t.Errorf("chunk size %d: chunked read differs from full read", chunkSize)
		}
	}
}

// TestHeaderOnlyReads verifies that reads of header and central directory
// bytes do not call the open function.
func TestHeaderOnlyReads(t *testing.T) {
	a, err := New([]File{{Name: "test.txt", Size: 7}}, func(name string) ([]byte, error) {
		t.Errorf("open(%q) called", name)
		return nil, fmt.Errorf("unexpected open")
	})
	if err != nil {
		t.Fatal(err)
	}
	// The local header is 30 + len("test.txt") bytes, and the 7 bytes of file
	// data follow it.
	headerLen := int64(30 + len("test.txt"))
	a.ReadAt(make([]byte, headerLen), 0)
	a.ReadAt(make([]byte, a.Size()-headerLen-7), headerLen+7)
}

func TestNewValidation(t *testing.T) {
	absPath, err := filepath.Abs("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	tooMany := make([]File, math.MaxUint16)
	for i := range tooMany {
		tooMany[i].Name = fmt.Sprint(i)
	}
	cases := []struct {
		name     string
		files    []File
		tooLarge bool
	}{
		{"empty_name", []File{{Name: "", Size: 5}}, false},
		{"absolute_path", []File{{Name: absPath}}, false},
		{"negative_size", []File{{Name: "a.txt", Size: -1}}, false},
		{"too_many_files", tooMany, true},
		{"too_large", []File{{Name: "big", Size: math.MaxUint32}}, true},
	}
	for _, tc := range cases {
		_, err := New(tc.files, nil)
		if err == nil {
			t.Errorf("%s: New returned no error", tc.name)
		} else if got := errors.Is(err, ErrTooLarge); got != tc.tooLarge {
			t.Errorf("%s: errors.Is(%v, ErrTooLarge) = %v; want %v", tc.name, err, got, tc.tooLarge)
		}
	}
}

func TestReadAtBounds(t *testing.T) {
	a := newTestArchive(t, map[string][]byte{
		"a.txt": []byte("hello"),
	})
	buf := make([]byte, 10)
	for _, off := range []int64{a.Size(), a.Size() + 100} {
		if n, err := a.ReadAt(buf, off); n != 0 || err != io.EOF {
			t.Errorf("ReadAt(off=%d) = %d, %v; want 0, io.EOF", off, n, err)
		}
	}
	if n, err := a.ReadAt(make([]byte, a.Size()+1), 0); n != int(a.Size()) || err != io.EOF {
		t.Errorf("ReadAt past end = %d, %v; want %d, io.EOF", n, err, a.Size())
	}
	if _, err := a.ReadAt(buf, -10); err == nil {
		t.Error("ReadAt with negative offset: got nil error")
	}
}

// TestUTF8Flag checks that the UTF-8 flag agrees with zip.Writer.CreateHeader.
func TestUTF8Flag(t *testing.T) {
	for _, name := range []string{"a.txt", "foo~bar.go", `a\b`, "日本.txt", "\xff.txt"} {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		if _, err := zw.CreateHeader(&zip.FileHeader{
			Name: name,
		}); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		want := readFlags(t, buf.Bytes())

		a, err := New([]File{{Name: name}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := readFlags(t, readAll(t, a)); got&0x800 != want&0x800 {
			t.Errorf("%q: UTF-8 flag = %v; want %v", name, got&0x800 != 0, want&0x800 != 0)
		}
	}
}

func readFlags(t *testing.T, data []byte) uint16 {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return zr.File[0].Flags
}

// TestShortFile checks that ReadAt returns an error when the open function
// returns fewer bytes than the file size.
func TestShortFile(t *testing.T) {
	a, err := New([]File{{Name: "a.txt", Size: 5}}, func(string) ([]byte, error) {
		return []byte("hel"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ReadAt(make([]byte, a.Size()), 0); err == nil || err == io.EOF {
		t.Errorf("ReadAt = %v; want error for short file", err)
	}
}

// newTestArchive returns an archive of contents.
func newTestArchive(t *testing.T, contents map[string][]byte) *Archive {
	t.Helper()
	var files []File
	for name, data := range contents {
		files = append(files, File{
			Name: name,
			Size: int64(len(data)),
		})
	}
	a, err := New(files, func(name string) ([]byte, error) {
		return contents[name], nil
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func readAll(t *testing.T, a *Archive) []byte {
	t.Helper()
	data, err := io.ReadAll(io.NewSectionReader(a, 0, a.Size()))
	if err != nil {
		t.Fatal(err)
	}
	return data
}
