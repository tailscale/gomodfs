// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package synthzip

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"sort"
	"unicode/utf8"
)

// ErrTooLarge is the error that [New] returns when the archive is too large
// for the ZIP32 format.
var ErrTooLarge = errors.New("synthzip: archive too large for ZIP32")

// See zip spec at https://pkware.cachefly.net/webdocs/casestudies/APPNOTE.TXT

// File describes a file to include in the synthetic zip archive.
type File struct {
	// Name is the full path in the zip (e.g. "foo/bar/main.go"), passed to the
	// open function when its contents need to be read. It cannot be an absolute
	// path, and is always forward slash-separated, even on Windows.
	Name string

	// Size is the uncompressed file size in bytes. It will remain uncompressed
	// in the zip archive (method STORE).
	Size int64
}

type regionKind uint8

const (
	regionLocalHeader regionKind = iota
	regionFileData
	regionCentralDir
	regionEOCD
)

type region struct {
	offset int64
	length int64
	kind   regionKind
	index  int // index into Archive.files
}

var _ io.ReaderAt = (*Archive)(nil)

// Archive implements a virtual, read-only ZIP archive. Use [New] to construct
// a functional [Archive]. It implements [io.ReaderAt] for reading the archive
// contents. It has no read offset, so it is safe for concurrent use. Use
// [io.NewSectionReader] to read it as a stream.
type Archive struct {
	files        []File
	regions      []region
	localOffsets []int64 // local header offset per file, needed by central dir entries
	cdOffset     int64
	cdSize       int64
	size         int64
	open         func(name string) ([]byte, error)
}

// New creates a new [Archive] from the given file list. Files appear in the zip
// in the order provided. Returns an error if any file has an empty name or
// negative size, or if the archive is too large for the ZIP32 format. The open
// function will not be called during construction. It will be passed the
// provided file name from files when a read on the returned [Archive] requires
// its contents, and must return all of them.
func New(files []File, open func(name string) ([]byte, error)) (*Archive, error) {
	var (
		off          int64
		regions      []region
		localOffsets = make([]int64, len(files))
	)
	// A count of 0xFFFF tells readers to look for ZIP64 records.
	if len(files) >= math.MaxUint16 {
		return nil, fmt.Errorf("%w: %d files", ErrTooLarge, len(files))
	}
	for i, f := range files {
		if f.Name == "" {
			return nil, fmt.Errorf("synthzip: file %d has empty name", i)
		}
		if f.Name[0] == '/' || filepath.IsAbs(f.Name) {
			return nil, fmt.Errorf("synthzip: file %d (%q) has absolute path", i, f.Name)
		}
		if len(f.Name) > math.MaxUint16 {
			return nil, fmt.Errorf("%w: file %d has a name that is too long", ErrTooLarge, i)
		}
		if f.Size < 0 {
			return nil, fmt.Errorf("synthzip: file %d (%q) has negative size", i, f.Name)
		}

		// Local file header.
		localOffsets[i] = off
		headerLen := 30 + int64(len(f.Name))
		regions = append(regions, region{
			offset: off,
			length: headerLen,
			kind:   regionLocalHeader,
			index:  i,
		})
		off += headerLen

		// File data.
		if f.Size > 0 {
			regions = append(regions, region{
				offset: off,
				length: f.Size,
				kind:   regionFileData,
				index:  i,
			})
			off += f.Size
		}
	}

	// Central directory.
	cdOffset := off
	for i, f := range files {
		nameLen := int64(len(f.Name))
		entryLen := 46 + nameLen
		regions = append(regions, region{
			offset: off,
			length: entryLen,
			kind:   regionCentralDir,
			index:  i,
		})
		off += entryLen
	}
	cdSize := off - cdOffset

	// EOCD
	regions = append(regions, region{
		offset: off,
		length: 22,
		kind:   regionEOCD,
	})
	off += 22

	// All sizes and offsets are less than the total size.
	if off > math.MaxUint32 {
		return nil, fmt.Errorf("%w: size %d", ErrTooLarge, off)
	}

	return &Archive{
		regions:      regions,
		files:        files,
		localOffsets: localOffsets,
		open:         open,
		size:         off,
		cdOffset:     cdOffset,
		cdSize:       cdSize,
	}, nil
}

// Size returns the total size of the zip archive in bytes. This is available
// immediately after construction with no I/O.
func (a *Archive) Size() int64 {
	return a.size
}

// ReadAt reads len(p) bytes starting at byte offset off from the synthetic zip.
// It will lazily read file contents if the range overlaps file data regions.
func (a *Archive) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("synthzip: negative offset %d", off)
	}
	if off >= a.Size() {
		return 0, io.EOF
	}

	end := min(off+int64(len(p)), a.Size())

	// Find first region overlapping [off, end).
	ri := sort.Search(len(a.regions), func(i int) bool {
		r := &a.regions[i]
		return r.offset+r.length > off
	})

	cur := off
	total := 0
	for ; ri < len(a.regions) && cur < end; ri++ {
		r := &a.regions[ri]
		if r.offset >= end {
			break
		}

		// Overlap: [regionStart, regionEnd)
		regionStart := max(cur, r.offset)
		regionEnd := min(end, r.offset+r.length)

		// Offset within the region's data
		intraOffset := regionStart - r.offset
		n := int(regionEnd - regionStart)
		dst := p[regionStart-off : regionEnd-off]

		switch r.kind {
		case regionLocalHeader:
			hdr := makeLocalHeader(a.files[r.index])
			copy(dst, hdr[intraOffset:intraOffset+int64(n)])

		case regionCentralDir:
			entry := makeCentralDirEntry(a.files[r.index], a.localOffsets[r.index])
			copy(dst, entry[intraOffset:intraOffset+int64(n)])

		case regionEOCD:
			eocd := makeEOCD(len(a.files), a.cdOffset, a.cdSize)
			copy(dst, eocd[intraOffset:intraOffset+int64(n)])

		case regionFileData:
			f := a.files[r.index]
			data, err := a.open(f.Name)
			if err != nil {
				return total, err
			}
			if int64(len(data)) != f.Size {
				return total, fmt.Errorf("synthzip: file %q has %d bytes, want %d", f.Name, len(data), f.Size)
			}
			copy(dst, data[intraOffset:])
		default:
			return 0, fmt.Errorf("synthzip: unknown region kind %d", r.kind)
		}

		total += n
		cur = regionEnd
	}

	if cur >= a.Size() {
		return total, io.EOF
	}
	return total, nil
}

func makeLocalHeader(f File) []byte {
	nameBytes := []byte(f.Name)
	buf := make([]byte, 30+len(nameBytes))
	binary.LittleEndian.PutUint32(buf[0:], 0x04034b50) // signature
	binary.LittleEndian.PutUint16(buf[4:], 20)         // version needed
	makeHeaderCommon(f, buf[6:])
	copy(buf[30:], nameBytes)
	return buf
}

func makeCentralDirEntry(f File, localOffset int64) []byte {
	nameBytes := []byte(f.Name)
	buf := make([]byte, 46+len(nameBytes))
	binary.LittleEndian.PutUint32(buf[0:], 0x02014b50) // signature
	binary.LittleEndian.PutUint16(buf[4:], 0x0314)     // version made by: Unix, 2.0
	binary.LittleEndian.PutUint16(buf[6:], 20)         // version needed
	makeHeaderCommon(f, buf[8:])
	binary.LittleEndian.PutUint16(buf[32:], 0)                   // file comment length
	binary.LittleEndian.PutUint16(buf[34:], 0)                   // disk number start
	binary.LittleEndian.PutUint16(buf[36:], 0)                   // internal attrs
	binary.LittleEndian.PutUint32(buf[38:], 0o644<<16)           // external attrs: Unix 0644
	binary.LittleEndian.PutUint32(buf[42:], uint32(localOffset)) // local header offset
	copy(buf[46:], nameBytes)
	return buf
}

func makeHeaderCommon(f File, buf []byte) {
	var flags uint16
	if valid, require := detectUTF8(f.Name); valid && require {
		flags = 0x800 // UTF-8 name
	}
	binary.LittleEndian.PutUint16(buf[0:], flags)                // flags
	binary.LittleEndian.PutUint16(buf[2:], 0)                    // compression: store
	binary.LittleEndian.PutUint16(buf[4:], 0)                    // mod time
	binary.LittleEndian.PutUint16(buf[6:], 0x0021)               // mod date: 1980-01-01
	binary.LittleEndian.PutUint32(buf[8:], 0)                    // crc32: not known
	binary.LittleEndian.PutUint32(buf[12:], uint32(f.Size))      // compressed size
	binary.LittleEndian.PutUint32(buf[16:], uint32(f.Size))      // uncompressed size
	binary.LittleEndian.PutUint16(buf[20:], uint16(len(f.Name))) // name length
	binary.LittleEndian.PutUint16(buf[22:], 0)                   // extra field length
}

func makeEOCD(numFiles int, cdOffset, cdSize int64) []byte {
	buf := make([]byte, 22)
	binary.LittleEndian.PutUint32(buf[0:], 0x06054b50)        // signature
	binary.LittleEndian.PutUint16(buf[4:], 0)                 // disk number
	binary.LittleEndian.PutUint16(buf[6:], 0)                 // disk with CD
	binary.LittleEndian.PutUint16(buf[8:], uint16(numFiles))  // entries on disk
	binary.LittleEndian.PutUint16(buf[10:], uint16(numFiles)) // total entries
	binary.LittleEndian.PutUint32(buf[12:], uint32(cdSize))   // CD size
	binary.LittleEndian.PutUint32(buf[16:], uint32(cdOffset)) // CD offset
	binary.LittleEndian.PutUint16(buf[20:], 0)                // comment length
	return buf
}

// detectUTF8 reports whether s is valid UTF-8, and whether s must be marked
// as UTF-8 because some readers decode it differently if it is not marked.
// It is a copy of the function in archive/zip, so that the flags agree with
// archive/zip.Writer.
func detectUTF8(s string) (valid, require bool) {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		// Officially, ZIP uses CP-437, but many readers use the system's
		// local character encoding. Most encoding are compatible with a large
		// subset of CP-437, which itself is ASCII-like.
		//
		// Forbid 0x7e and 0x5c since EUC-KR and Shift-JIS replace those
		// characters with localized currency and overline characters.
		if r < 0x20 || r > 0x7d || r == 0x5c {
			if !utf8.ValidRune(r) || (r == utf8.RuneError && size == 1) {
				return false, false
			}
			require = true
		}
	}
	return true, require
}
