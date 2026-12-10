// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package gomodfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/gomodfs/internal/synthzip"
	"github.com/winfsp/go-winfsp"
	"github.com/winfsp/go-winfsp/gofs"
	"golang.org/x/sys/windows"
)

type winFSPRunner struct {
	mfs *FS
	fs  *winfsp.FileSystem
}

func (mfs *FS) MountWinFSP(mntPoint string) (MountRunner, error) {
	fspFS, err := winfsp.Mount(
		fspBaseBehaviorWrapper{
			gofs.New(&fspFS{fs: mfs}).(goFSImpl),
		},
		mntPoint, // e.g. "M:"
		winfsp.FileSystemName("gomodfs"),
		// gomodfs paths are case-sensitive, like the GOMODCACHE layout it
		// emulates (which escapes capitals as "!x"). Say so: on a volume
		// that claims to be case-insensitive and not case-preserving,
		// Windows passes relative opens to us with the working directory's
		// path upcased, which we don't recognize.
		winfsp.CaseSensitive(true),
		winfsp.Attributes(winfsp.FspFSAttributeReadOnlyVolume|winfsp.FspFSAttributeCasePreservedNames),
	)
	if err != nil {
		return nil, fmt.Errorf("winfsp.Mount: %w", err)
	}

	s := &winFSPRunner{
		mfs: mfs,
		fs:  fspFS,
	}
	return s, nil
}

// foFSImpl is the interface implemented by the
// the "base" filesystem returned by [gofs.New].
type goFSImpl interface {
	winfsp.BehaviourBase
	winfsp.BehaviourGetSecurityByName
	winfsp.BehaviourCreate
	winfsp.BehaviourOverwrite
	winfsp.BehaviourReadDirectory
	winfsp.BehaviourGetFileInfo
	winfsp.BehaviourGetSecurity
	winfsp.BehaviourGetVolumeInfo
	winfsp.BehaviourSetVolumeLabel
	winfsp.BehaviourSetBasicInfo
	winfsp.BehaviourSetFileSize
	winfsp.BehaviourRead
	winfsp.BehaviourWrite
	winfsp.BehaviourFlush
	winfsp.BehaviourCanDelete
	winfsp.BehaviourCleanup
	winfsp.BehaviourRename
}

// fspBaseBehavior implements [winfsp.BehaviourBase] by
// wrapping a gofs.New filesystem.
//
// It exists purely so we can unset the windows.FILE_OPEN_NO_RECALL bit
// from OpenFile calls. Otherwise PowerShell sets it and then
// winfsp/gofs rejects the open, which is arguably a bug.
// But we just work around it for now.
type fspBaseBehaviorWrapper struct {
	goFSImpl
}

func (w fspBaseBehaviorWrapper) Open(fs *winfsp.FileSystemRef, name string,
	createOptions, grantedAccess uint32,
	info *winfsp.FSP_FSCTL_FILE_INFO,
) (uintptr, error) {
	// Clear the FILE_OPEN_NO_RECALL bit
	createOptions &^= windows.FILE_OPEN_NO_RECALL
	return w.goFSImpl.Open(fs, name, createOptions, grantedAccess, info)
}

// fspFS implements [gofs.FileSystem].
type fspFS struct {
	fs *FS
}

var _ gofs.FileSystem = &fspFS{}

func (pfs *fspFS) Mkdir(name string, perm os.FileMode) error {
	return os.ErrPermission // read-only filesystem
}

func (pfs *fspFS) Remove(name string) error {
	return os.ErrPermission // read-only filesystem
}

func (pfs *fspFS) Rename(source, target string) error {
	return os.ErrPermission // read-only filesystem
}

var (
	helloStat os.FileInfo = regFileInfo{
		name: "gomodfs hello.txt",
		size: int64(len(helloMsg)),
	}

	statusStat os.FileInfo = regFileInfo{
		name: statusFile,
		size: 4 << 10,
	}

	rootStat os.FileInfo = dirFileInfo{baseName: "\\"}
)

func unixifyPath(name string) string {
	// paths come in like "\\" or "\\some file.txt". Change them to forward slashes and
	// no leading slash.
	name = filepath.ToSlash(name)
	name = strings.TrimPrefix(name, "/")
	return name
}

func (pfs *fspFS) Stat(name string) (fi os.FileInfo, retErr error) {
	ctx := context.Background()
	name = unixifyPath(name)
	if pfs.fs.Verbose {
		defer func() {
			log.Printf("fspFS.Stat(%q) = %v, %v", name, fi, retErr)
		}()
	}

	if name == "" {
		return rootStat, nil
	}
	if name == "gomodfs hello.txt" {
		return helloStat, nil
	}

	d := pfs
	base := path.Base(name)
	sp := d.fs.Stats.StartSpan("fsp.Stat")
	defer func() {
		spErr := retErr
		if errors.Is(spErr, os.ErrNotExist) {
			spErr = nil // don't count not-found errors
		}
		sp.End(spErr)
	}()

	dp := parsePath(name)
	if dp.NotExist {
		d.fs.Stats.StartSpan("fsp.Stat.NotExist").End(nil)
		return nil, os.ErrNotExist
	}
	if dp.WellKnown != "" {
		if dp.WellKnown == statusFile {
			return statusStat, nil
		}
		trip, _ := isTSGoModule(dp.ModVersion)
		return regFileInfo{name: name, size: int64(len(tsgoExtractedFileContents(trip.Hash)))}, nil
	}
	if ext := dp.CacheDownloadFileExt; ext != "" {
		sp := d.fs.Stats.StartSpan("fsp.Stat-et-" + ext)
		size, err := d.fs.getMetaFileSize(ctx, dp.ModVersion, ext)
		sp.End(err)
		if err != nil {
			log.Printf("Failed to get %s file for %v: %v", dp.CacheDownloadFileExt, dp.ModVersion, err)
			if errors.Is(err, synthzip.ErrTooLarge) {
				return nil, os.ErrNotExist // see getZipArchive
			}
			return nil, windows.STATUS_IO_DEVICE_ERROR
		}
		return regFileInfo{name: name, size: size}, nil
	}

	if !dp.InZip {
		sp := d.fs.Stats.StartSpan("fsp.Stat-not-zip")
		sp.End(nil)
		// Guess we're still building a directory.
		return dirFileInfo{baseName: base}, nil
	}

	mh, err := d.fs.getZipRoot(ctx, dp.ModVersion)
	if err != nil {
		log.Printf("Failed to get zip root for %v: %v", dp.ModVersion, err)
		return nil, windows.STATUS_IO_DEVICE_ERROR
	}
	spSS := d.fs.Stats.StartSpan("fsp.Stat/Store.Stat")
	fi, err = d.fs.Store.Stat(ctx, mh, dp.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			spSS.End(nil)
			return nil, os.ErrNotExist
		}
		log.Printf("Failed to get file %q in zip for %v: %v", dp.Path, dp.ModVersion, err)
		spSS.End(err)
		return nil, windows.STATUS_IO_DEVICE_ERROR
	}
	spSS.End(nil)
	return fi, nil
}

// rootDir returns the root directory, listing its well-known files along with
// the module path directories known so far (see [FS.knownSubdirs]).
func (pfs *fspFS) rootDir() gofs.File {
	ents := []os.FileInfo{
		helloStat,
		statusStat,
		dirFileInfo{baseName: "cache"},
	}
	for _, name := range pfs.fs.knownSubdirs("") {
		ents = append(ents, dirFileInfo{baseName: name})
	}
	return &dirWithEnts{
		fi:   rootStat,
		ents: ents,
	}
}

func (pfs *fspFS) OpenFile(name string, flag int, perm os.FileMode) (retFile gofs.File, retErr error) {
	if flag&os.O_WRONLY != 0 || flag&os.O_RDWR != 0 {
		return nil, os.ErrPermission // read-only filesystem
	}
	name = unixifyPath(name)

	if pfs.fs.Verbose {
		defer func() {
			log.Printf("fspFS.OpenFile(%q, %d) = %T, %v", name, flag, retFile, retErr)
		}()
	}

	if name == "" {
		return pfs.rootDir(), nil
	}
	if name == "gomodfs hello.txt" {
		return newFWPFileFromContents(name, []byte(helloMsg)), nil
	}

	ctx := context.Background()

	d := pfs
	base := path.Base(name)
	sp := d.fs.Stats.StartSpan("fsp.OpenFile")
	spOK := false
	defer func() {
		if spOK {
			sp.End(nil)
		} else {
			sp.End(retErr)
		}
	}()

	// Reject if any write flag is set.
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_TRUNC) != 0 {
		spOK = true // don't treat span as an error
		return nil, os.ErrPermission
	}
	dp := parsePath(name)
	if dp.NotExist {
		d.fs.Stats.StartSpan("fsp.Stat.NotExist").End(nil)
		return nil, os.ErrNotExist
	}
	if dp.WellKnown != "" {
		switch dp.WellKnown {
		case statusFile:
			return newFWPFileFromContents(base, pfs.fs.StatusJSON()), nil
		case wkTSGoExtracted:
			trip, _ := isTSGoModule(dp.ModVersion)
			return newFWPFileFromContents(base, tsgoExtractedFileContents(trip.Hash)), nil
		}
		return nil, os.ErrNotExist
	}
	if ext := dp.CacheDownloadFileExt; ext != "" {
		sp := d.fs.Stats.StartSpan("fsp.OpenFile-ext-" + ext)
		if ext == "zip" {
			archive, err := d.fs.getZipArchive(ctx, dp.ModVersion)
			sp.End(err)
			if err != nil {
				log.Printf("Failed to get zip archive for %v: %v", dp.ModVersion, err)
				if errors.Is(err, synthzip.ErrTooLarge) {
					return nil, os.ErrNotExist // see getZipArchive
				}
				return nil, windows.STATUS_IO_DEVICE_ERROR
			}
			return &winFSPRegularFile{
				fi: regFileInfo{
					name: base,
					size: archive.Size(),
				},
				ra: archive,
			}, nil
		}
		v, err := d.fs.getMetaFileByExt(ctx, dp.ModVersion, ext)
		sp.End(err)
		if err != nil {
			log.Printf("Failed to get %s file for %v: %v", dp.CacheDownloadFileExt, dp.ModVersion, err)
			return nil, windows.STATUS_IO_DEVICE_ERROR
		}
		return newFWPFileFromContents(name, v), nil
	}

	if !dp.InZip {
		d.fs.Stats.StartSpan("fsp.OpenFile-not-zip").End(nil)
		return newOutsideZipDir(d.fs, name), nil
	}

	mh, err := d.fs.getZipRoot(ctx, dp.ModVersion)
	if err != nil {
		log.Printf("Failed to get zip root for %v: %v", dp.ModVersion, err)
		return nil, windows.STATUS_IO_DEVICE_ERROR
	}
	fi, err := d.fs.Store.Stat(ctx, mh, dp.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		log.Printf("Failed to stat %q in %v: %v", dp.Path, dp.ModVersion, err)
		return nil, windows.STATUS_IO_DEVICE_ERROR
	}
	if fi.IsDir() {
		spanRD := d.fs.Stats.StartSpan("fsp.OpenFile-Readdir")
		ents, err := d.fs.Store.Readdir(ctx, mh, dp.Path)
		spanRD.End(err)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, os.ErrNotExist
			}
			log.Printf("Failed to readdir %q in %v: %v", dp.Path, dp.ModVersion, err)
			return nil, windows.STATUS_IO_DEVICE_ERROR
		}
		return wdDir{pathInZip: dp.Path, baseName: base, ents: ents}, nil
	}
	// Get the contents on the first read, not now: Windows opens files for
	// many things that don't read them, including every os.Stat.
	return &winFSPRegularFile{
		fi: regFileInfo{name: name, size: fi.Size()},
		getContents: func() ([]byte, error) {
			sp := d.fs.Stats.StartSpan("fsp.ReadAt-GetFile")
			contents, err := d.fs.GetFileContents(ctx, dp.ModVersion, mh, dp.Path)
			sp.End(err)
			if err != nil {
				log.Printf("Failed to read file %q in %v: %v", dp.Path, dp.ModVersion, err)
				return nil, windows.STATUS_IO_DEVICE_ERROR
			}
			return contents, nil
		},
	}, nil
}

func (s *winFSPRunner) Unmount() error {
	panic("TODO: unmount")
}

func (s *winFSPRunner) Wait() {
	for range time.NewTicker(time.Hour).C {
	}
}

type dirWithEnts struct {
	fi        os.FileInfo
	ents      []os.FileInfo
	gofs.File // embed nil pointer to implement but panic on surprise calls
}

func (f *dirWithEnts) Close() error { return nil }

func (f *dirWithEnts) Stat() (os.FileInfo, error) { return f.fi, nil }

func (f *dirWithEnts) Readdir(count int) (ents []os.FileInfo, err error) { return f.ents, nil }

const helloMsg = "Hello from gomodfs on WinFSP!\n"

func newFWPFileFromContents(baseName string, contents []byte) gofs.File {
	return &winFSPRegularFile{
		contents: contents,
		fi: regFileInfo{
			name: baseName,
			size: int64(len(contents)),
		},
	}
}

type winFSPRegularFile struct {
	fi os.FileInfo

	// getContents, if non-nil, returns the file's contents. It's called on
	// the first ReadAt, and again on later ones until it succeeds.
	getContents func() ([]byte, error)

	// ra, if non-nil, is used for reads in place of the contents.
	ra io.ReaderAt

	mu       sync.Mutex
	contents []byte // the contents, once known
	haveData bool   // contents is valid
}

// data returns the file's contents, getting them first if needed.
func (f *winFSPRegularFile) data() ([]byte, error) {
	if f.getContents == nil {
		return f.contents, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.haveData {
		contents, err := f.getContents()
		if err != nil {
			return nil, err
		}
		f.contents, f.haveData = contents, true
	}
	return f.contents, nil
}

func (f *winFSPRegularFile) Close() error { return nil }

func (f *winFSPRegularFile) Sync() error               { return nil }
func (f *winFSPRegularFile) Truncate(size int64) error { return os.ErrPermission }
func (f *winFSPRegularFile) Write(p []byte) (n int, err error) {
	return 0, os.ErrPermission
}
func (f *winFSPRegularFile) WriteAt(p []byte, off int64) (n int, err error) {
	return 0, os.ErrPermission
}

func (f *winFSPRegularFile) Readdir(count int) (ents []os.FileInfo, err error) {
	return nil, os.ErrInvalid
}

func (f *winFSPRegularFile) Read(p []byte) (n int, err error) {
	panic("unused") // winfsp uses ReadAt only
}

func (f *winFSPRegularFile) ReadAt(p []byte, off int64) (n int, err error) {
	if f.ra != nil {
		n, err = f.ra.ReadAt(p, off)
		if err == io.EOF && n > 0 {
			err = nil
		}
		if err != nil && err != io.EOF {
			return n, windows.STATUS_IO_DEVICE_ERROR
		}
		return n, err
	}
	contents, err := f.data()
	if err != nil {
		return 0, err
	}
	n = copy(p, contents[min(off, int64(len(contents))):])
	if n == 0 && len(p) > 0 {
		return 0, io.EOF
	}
	return n, nil
}

func (f *winFSPRegularFile) Seek(offset int64, whence int) (int64, error) {
	panic("unused") // winfsp only uses Seek for Renames, which we don't support (being read-only)
}

func (f *winFSPRegularFile) Stat() (os.FileInfo, error) {
	return f.fi, nil
}
