// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// synthzip builds a virtual, read-only ZIP archive from a static set of file
// metadata without materialising the full archive. It loads file contents lazily
// via a user-provided function, so it keeps only the metadata in memory.
//
// Callers must provide file metadata upfront as a list of [File] entries
// (name and size) to [New]. The returned [Archive] implements [io.ReaderAt].
//
// Archives use the STORE method (no compression). The CRC-32 fields are zero,
// because synthzip does not read file contents to make the headers. Go's
// archive/zip package reads such archives without error, but other tools can
// give warnings or errors. All files are written with Unix mode 0644 and a
// modification time of 1980-01-01 00:00:00 (the ZIP epoch).
//
// The open function passed to [New] is called lazily and only for byte ranges
// that include file data. It may be called multiple times in a single
// [Archive.ReadAt] call if the range spans multiple files.
//
// The archive size is limited to 4 GiB and fewer than 65535 files (ZIP32
// format). ZIP64
// extensions are not supported.
package synthzip
