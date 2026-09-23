// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package gomodfs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/tailscale/gomodfs/internal/synthzip"
	"github.com/tailscale/gomodfs/store"
	"golang.org/x/net/webdav"
)

func (f *FS) newWebDAVHandler(debug bool) http.Handler {
	wh := &webdav.Handler{
		Prefix: "/",
		FileSystem: webdavFS{
			fs:      f,
			verbose: debug,
		},
		LockSystem: webdav.NewMemLS(), // shouldn't be needed; but required to be non-nil
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if debug {
			log.Printf("webdav %s %s", r.Method, r.URL.Path)
		}
		sp := f.Stats.StartSpan("webdav.ServeHTTP." + r.Method)
		defer sp.End(nil) // TODO: track errors too

		// If if the request is a conditional content request (GET or HEAD),
		// just says it's always not modified because all our content is immutable.
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if r.Header.Get("If-Modified-Since") != "" || r.Header.Get("If-None-Match") != "" {
				f.Stats.StartSpan("webdav.NotModified").End(nil)
				w.WriteHeader(http.StatusNotModified)
				return
			}

			// For GET/HEAD requests (for file content, not for directory listings),
			// set a long Expires header.
			expires := time.Now().UTC().AddDate(0, 3, 0) // 3 months? sure.
			w.Header().Set("Expires", expires.Format(http.TimeFormat))
		}

		wh.ServeHTTP(w, r)
	})
}

type webdavFS struct {
	fs      *FS
	verbose bool
}

func (d webdavFS) Mkdir(_ context.Context, _ string, _ os.FileMode) error { return os.ErrPermission }
func (d webdavFS) RemoveAll(_ context.Context, _ string) error            { return os.ErrPermission }
func (d webdavFS) Rename(_ context.Context, _, _ string) error            { return os.ErrPermission }

func (d webdavFS) Stat(ctx context.Context, name string) (fi os.FileInfo, retErr error) {
	base := path.Base(name)
	sp := d.fs.Stats.StartSpan("webdav.Stat")
	defer func() {
		spErr := retErr
		if errors.Is(spErr, os.ErrNotExist) {
			spErr = nil // don't count not-found errors
		}
		sp.End(spErr)
	}()

	if d.verbose {
		defer func() {
			log.Printf("webdavFS.Stat(%q) = %T, %v", name, fi, retErr)
		}()
	}

	dp := parsePath(name)
	if dp.NotExist {
		d.fs.Stats.StartSpan("webdav.Stat.NotExist").End(nil)
		return nil, os.ErrNotExist
	}
	if dp.WellKnown != "" {
		if dp.WellKnown == wkTSGoExtracted {
			trip, _ := isTSGoModule(dp.ModVersion)
			return regFileInfo{name: name, size: int64(len(tsgoExtractedFileContents(trip.Hash)))}, nil
		}
		return regFileInfo{name: name, size: 123}, nil
	}
	if ext := dp.CacheDownloadFileExt; ext != "" {
		sp := d.fs.Stats.StartSpan("webdav.Stat-et-" + ext)
		size, err := d.fs.getMetaFileSize(ctx, dp.ModVersion, ext)
		sp.End(err)
		if err != nil {
			log.Printf("Failed to get %s file for %v: %v", dp.CacheDownloadFileExt, dp.ModVersion, err)
			if errors.Is(err, synthzip.ErrTooLarge) {
				return nil, os.ErrNotExist // see getZipArchive
			}
			return nil, syscall.EIO
		}
		return regFileInfo{name: name, size: size}, nil
	}

	if !dp.InZip {
		sp := d.fs.Stats.StartSpan("webdav.Stat-not-zip")
		sp.End(nil)
		// Guess we're still building a directory.
		return dirFileInfo{baseName: base}, nil
	}

	mh, err := d.fs.getZipRoot(ctx, dp.ModVersion)
	if err != nil {
		return nil, err
	}
	spSS := d.fs.Stats.StartSpan("webdav.Stat/Store.Stat")
	fi, err = d.fs.Store.Stat(ctx, mh, dp.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			spSS.End(nil)
			return nil, os.ErrNotExist
		}
		log.Printf("Failed to get file %q in zip for %v: %v", dp.Path, dp.ModVersion, err)
		spSS.End(err)
		return nil, err
	}
	spSS.End(nil)
	return fi, nil
}

func newWDFileFromContents(name string, contents []byte) webdav.File {
	sr := io.NewSectionReader(bytes.NewReader(contents), 0, int64(len(contents)))
	return wdRegularFile{
		ReadSeeker: sr,
		Closer:     io.NopCloser(sr),
		size:       int64(len(contents)),
		path:       name,
	}
}

func (d webdavFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (retFile webdav.File, retErr error) {
	base := path.Base(name)
	sp := d.fs.Stats.StartSpan("webdav.OpenFile")
	spOK := false
	defer func() {
		if spOK {
			sp.End(nil)
		} else {
			sp.End(retErr)
		}
	}()

	if d.verbose {
		defer func() {
			log.Printf("webdavFS.OpenFile(%q, %d) = %T, %v", name, flag, retFile, retErr)
		}()
	}

	// Reject if any write flag is set.
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_TRUNC) != 0 {
		spOK = true // don't treat span as an error
		return nil, os.ErrPermission
	}
	dp := parsePath(name)
	if dp.NotExist {
		d.fs.Stats.StartSpan("webdav.Stat.NotExist").End(nil)
		return nil, os.ErrNotExist
	}
	if dp.WellKnown != "" {
		switch dp.WellKnown {
		case statusFile:
			return newWDFileFromContents(base, d.fs.StatusJSON()), nil
		case wkTSGoExtracted:
			trip, _ := isTSGoModule(dp.ModVersion)
			return newWDFileFromContents(base, tsgoExtractedFileContents(trip.Hash)), nil
		}
		return nil, os.ErrNotExist
	}
	if ext := dp.CacheDownloadFileExt; ext != "" {
		sp := d.fs.Stats.StartSpan("webdav.OpenFile-ext-" + ext)
		if ext == "zip" {
			archive, err := d.fs.getZipArchive(ctx, dp.ModVersion)
			sp.End(err)
			if err != nil {
				log.Printf("Failed to get zip archive for %v: %v", dp.ModVersion, err)
				if errors.Is(err, synthzip.ErrTooLarge) {
					return nil, os.ErrNotExist // see getZipArchive
				}
				return nil, syscall.EIO
			}
			return wdRegularFile{
				ReadSeeker: io.NewSectionReader(archive, 0, archive.Size()),
				Closer:     io.NopCloser(nil),
				size:       archive.Size(),
				path:       name,
			}, nil
		}
		v, err := d.fs.getMetaFileByExt(ctx, dp.ModVersion, ext)
		sp.End(err)
		if err != nil {
			log.Printf("Failed to get %s file for %v: %v", dp.CacheDownloadFileExt, dp.ModVersion, err)
			return nil, syscall.EIO
		}
		return newWDFileFromContents(name, v), nil
	}

	if !dp.InZip {
		d.fs.Stats.StartSpan("webdav.OpenFile-not-zip").End(nil)
		return newOutsideZipDir(d.fs, name), nil
	}

	mh, err := d.fs.getZipRoot(ctx, dp.ModVersion)
	if err != nil {
		return nil, err
	}
	spanGF := d.fs.Stats.StartSpan("webdav.OpenFile-GetFile")
	contents, err := d.fs.Store.GetFile(ctx, mh, dp.Path)
	if err != nil {
		if errors.Is(err, store.ErrIsDir) {
			spanRD := d.fs.Stats.StartSpan("webdav.OpenFile-Readdir")
			ents, err := d.fs.Store.Readdir(ctx, mh, dp.Path)
			spanRD.End(err)
			if err != nil {
				spanGF.End(err)
				return nil, err
			}
			spanGF.End(nil)
			return wdDir{pathInZip: dp.Path, baseName: base, ents: ents}, nil
		}
		spanGF.End(err)
		return nil, err
	}
	spanGF.End(nil)
	return newWDFileFromContents(name, contents), nil
}

type wdRegularFile struct {
	io.ReadSeeker
	io.Closer
	size int64
	path string // inside zip
}

func (wd wdRegularFile) Stat() (os.FileInfo, error) {
	return regFileInfo{name: wd.path, size: wd.size}, nil
}

func (wdRegularFile) Readdir(count int) ([]fs.FileInfo, error) {
	return nil, os.ErrInvalid
}

func (wdRegularFile) Write([]byte) (int, error) {
	return 0, os.ErrInvalid
}

var creationDateProp = xml.Name{Space: "DAV:", Local: "creationdate"}

var (
	fakeStaticFileTime = store.FakeStaticFileTime
)

var staticDeadProps = map[xml.Name]webdav.Property{
	creationDateProp: {
		XMLName:  creationDateProp,
		InnerXML: []byte("<D:creationdate xmlns:D=\"DAV:\">" + fakeStaticFileTime.Format(time.RFC3339) + "</D:creationdate>"),
	},
}

// Implement DeadPropsHolder so we can set a creation date, which macOS maybe
// reportedly expects? It at least asks for it.
var _ webdav.DeadPropsHolder = wdRegularFile{}

func (wd wdRegularFile) DeadProps() (map[xml.Name]webdav.Property, error) {
	return staticDeadProps, nil
}
func (wd wdRegularFile) Patch([]webdav.Proppatch) ([]webdav.Propstat, error) {
	return nil, webdav.ErrNotImplemented
}

// wdDir is a [webdav.File] implementation that represents a directory
// in the gomodfs store.
type wdDir struct {
	dummyFSPGoFileDir

	pathInZip string // the path within the zip file, for debug logs
	baseName  string
	ents      []store.Dirent
}

func (wd wdDir) Stat() (os.FileInfo, error) {
	return dirFileInfo{baseName: wd.baseName}, nil
}

func (wd wdDir) Close() error                   { return nil }
func (wd wdDir) Read([]byte) (int, error)       { return 0, os.ErrInvalid }
func (wd wdDir) Write([]byte) (int, error)      { return 0, os.ErrInvalid }
func (wd wdDir) Seek(int64, int) (int64, error) { return 0, os.ErrInvalid }
func (wd wdDir) Readdir(count int) ([]fs.FileInfo, error) {
	if count > 0 {
		panic("unexpected; webdav never passes count > 0")
	}
	fis := make([]fs.FileInfo, len(wd.ents))
	for i, ent := range wd.ents {
		if ent.Mode.IsDir() {
			fis[i] = dirFileInfo{baseName: ent.Name}
		} else {
			fis[i] = regFileInfo{name: ent.Name, size: ent.Size, mode: ent.Mode.Perm()}
		}
	}
	return fis, nil
}

// Implement DeadPropsHolder so we can set a creation date, which macOS maybe
// reportedly expects? It at least asks for it.
var _ webdav.DeadPropsHolder = wdDir{}

func (wdDir) DeadProps() (map[xml.Name]webdav.Property, error) {
	return staticDeadProps, nil
}
func (wdDir) Patch([]webdav.Proppatch) ([]webdav.Propstat, error) {
	return nil, webdav.ErrNotImplemented
}

var openSetFile = regFileInfo{
	name:    ".vfs-openset-dir",
	size:    0,
	mode:    0444,
	modTime: fakeStaticFileTime,
}

type regFileInfo struct {
	name       string
	size       int64
	mode       os.FileMode // 0644/0755. No type bits.
	modTime    time.Time
	modTimeNow bool
}

func (r regFileInfo) Name() string      { return r.name }
func (r regFileInfo) Size() int64       { return r.size }
func (r regFileInfo) Mode() os.FileMode { return cmp.Or(r.mode, 0444) }
func (r regFileInfo) ModTime() time.Time {
	if r.modTimeNow {
		return time.Now()
	}
	if !r.modTime.IsZero() {
		return r.modTime
	}
	return fakeStaticFileTime
}
func (r regFileInfo) IsDir() bool { return false }
func (r regFileInfo) Sys() any    { return nil }

type dirFileInfo struct {
	baseName string
}

func (d dirFileInfo) Name() string {
	if d.baseName == "" {
		panic("dirFileInfo.Name called with empty baseName")
	}
	return d.baseName
}
func (dirFileInfo) Mode() os.FileMode  { return os.ModeDir | 0555 }
func (dirFileInfo) Size() int64        { return 0 }
func (dirFileInfo) ModTime() time.Time { return fakeStaticFileTime }
func (dirFileInfo) IsDir() bool        { return true }
func (dirFileInfo) Sys() any           { return nil }

// outsideZipDir is a directory outside of any module's zip contents, such as
// the root, "github.com", or "github.com/dblohm7". Any name can be looked up
// within it, but its listing contains only the subdirectories known so far
// (see [FS.knownSubdirs]).
//
// It's used by both the WebDAV and WinFsp frontends.
type outsideZipDir struct {
	fs *FS

	path     string // slash-separated path from the root; "" for the root itself
	baseName string
	dummyFSPGoFileDir
	webdav.File
}

// newOutsideZipDir returns an outsideZipDir for name, a slash-separated path
// that may have leading or trailing slashes.
func newOutsideZipDir(fs *FS, name string) *outsideZipDir {
	name = strings.Trim(name, "/")
	baseName := path.Base(name)
	if name == "" {
		baseName = "/"
	}
	return &outsideZipDir{fs: fs, path: name, baseName: baseName}
}

func (d *outsideZipDir) Stat() (os.FileInfo, error) {
	return dirFileInfo{baseName: d.baseName}, nil
}

func (d *outsideZipDir) Close() error { return nil }

func (d *outsideZipDir) Readdir(count int) ([]fs.FileInfo, error) {
	var fis []fs.FileInfo
	if d.path == "" {
		fis = append(fis, dirFileInfo{baseName: "cache"})
	}
	for _, name := range d.fs.knownSubdirs(d.path) {
		fis = append(fis, dirFileInfo{baseName: name})
	}
	return fis, nil
}

var _ webdav.DeadPropsHolder = (*outsideZipDir)(nil)

func (d *outsideZipDir) DeadProps() (map[xml.Name]webdav.Property, error) {
	return staticDeadProps, nil
}

func (d *outsideZipDir) Patch([]webdav.Proppatch) ([]webdav.Propstat, error) {
	return nil, webdav.ErrNotImplemented
}

// dummyFSPGoFileDir is an empty struct to embed to add
// winfsp/gofs.File methods that we don't need to implement
// on a directory.
type dummyFSPGoFileDir struct{}

func (dummyFSPGoFileDir) ReadAt(p []byte, off int64) (n int, err error) {
	return 0, os.ErrInvalid
}

// For winfsp.go to use; outsideZipDir needs to implement winfsp/gofs.File.
func (dummyFSPGoFileDir) Sync() error { return nil }

func (dummyFSPGoFileDir) Truncate(int64) error { return os.ErrPermission }

func (dummyFSPGoFileDir) WriteAt(p []byte, off int64) (n int, err error) {
	return 0, os.ErrInvalid
}
