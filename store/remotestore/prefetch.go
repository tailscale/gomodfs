// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package remotestore

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strings"
)

// Prefetching.
//
// Fetching a module's files one GET at a time, as the client's filesystem
// asks for them, costs a round trip per file, which dominates a cold
// "go list" of a large module graph. So when a GetFile has to fetch a file
// that no prefetch fetched, the Store also fetches other files of the same
// prefetch class of the module version in the background, many at a time,
// and holds them until GetFile asks for them.
//
// Each such GetFile queues up to defaultPrefetchBudgetFiles files of up to
// defaultPrefetchBudgetBytes in all, nearest first: the rest of the file's
// directory (usually the rest of its package), then the directories under
// it, then the rest of the module version. Files that an earlier prefetch
// queued aren't queued again, so a client reading much of a big module
// keeps prefetching where the last prefetch left off.
//
// The classes keep a client that only wants a module's non-test files from
// fetching its tests, and vice versa: _test.go files are prefetched only
// after a test file, and other files only after another file. Neither class
// includes files under testdata directories, which only the module's own
// tests use, or files larger than maxPrefetchFileSize, which the client may
// never read.

// prefetchClass is a class of files that are prefetched together.
type prefetchClass int

const (
	prefetchNone    prefetchClass = 0 // not prefetched
	prefetchNonTest prefetchClass = 1 // files other than tests
	prefetchTest    prefetchClass = 2 // _test.go files
)

const (
	// maxPrefetchFileSize is the size of the largest file that's prefetched.
	maxPrefetchFileSize = 64 << 10

	// defaultPrefetchInFlight is the default of Store.PrefetchInFlight.
	defaultPrefetchInFlight = 64

	// defaultPrefetchBudgetFiles and defaultPrefetchBudgetBytes bound how
	// many files, and bytes of them, one GetFile's prefetch queues.
	defaultPrefetchBudgetFiles = 2048
	defaultPrefetchBudgetBytes = 32 << 20

	// maxPrefetchedBytes bounds the size of the prefetched files that no
	// GetFile has asked for yet. Past it, the oldest are dropped.
	maxPrefetchedBytes = 256 << 20
)

// classOf returns the prefetch class of the file at filePath, of size size.
func classOf(filePath string, size int64) prefetchClass {
	if size > maxPrefetchFileSize {
		return prefetchNone
	}
	if filePath == "testdata" || strings.HasPrefix(filePath, "testdata/") || strings.Contains(filePath, "/testdata/") {
		return prefetchNone
	}
	if strings.HasSuffix(filePath, "_test.go") {
		return prefetchTest
	}
	return prefetchNonTest
}

// fileKey identifies a file in a module version.
type fileKey struct {
	rmh  *remoteModHandle
	path string
}

// prefetchEntry is a file that a prefetch will fetch, is fetching, or has
// fetched, which no GetFile has taken yet.
type prefetchEntry struct {
	started bool          // whether a prefetch worker is fetching it
	done    chan struct{} // closed when data and err are set
	data    []byte
	err     error
}

// prefetchInFlight returns how many files the Store prefetches at once.
func (s *Store) prefetchInFlight() int {
	return cmp.Or(s.PrefetchInFlight, defaultPrefetchInFlight)
}

// takePrefetched returns the contents of the file k, if it was prefetched,
// and whether it was. If its prefetch hasn't started, it cancels it and
// reports false, so the caller fetches it itself instead of waiting behind
// the rest of the queue. If its prefetch is in flight, it waits for it.
// Either way, the entry is gone afterward: the client caches what it reads.
func (s *Store) takePrefetched(ctx context.Context, k fileKey) ([]byte, bool) {
	s.mu.Lock()
	e, ok := s.prefetched[k]
	if !ok {
		s.mu.Unlock()
		return nil, false
	}
	if !e.started {
		delete(s.prefetched, k)
		s.mu.Unlock()
		return nil, false
	}
	s.mu.Unlock()

	select {
	case <-e.done:
	case <-ctx.Done():
		return nil, false
	}

	s.mu.Lock()
	if s.prefetched[k] == e {
		delete(s.prefetched, k)
		s.prefetchedBytes -= int64(len(e.data))
	}
	s.mu.Unlock()
	if e.err != nil {
		return nil, false
	}
	s.prefetchHits.Add(1)
	return e.data, true
}

// maybePrefetch starts prefetching files of class in rmh after a GetFile of
// skip that no prefetch served, within the budget of prefetchBudget: those in
// skip's directory first, then those under it, then the rest of the module
// version, skipping any that an earlier prefetch already queued.
func (s *Store) maybePrefetch(ctx context.Context, rmh *remoteModHandle, class prefetchClass, skip string) {
	if class == prefetchNone || s.PrefetchInFlight < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rmh.prefetchQueued == nil {
		rmh.prefetchQueued = make(map[string]bool)
	}
	rmh.prefetchQueued[skip] = true
	sorted := rmh.classPaths[class]
	if sorted == nil {
		sorted = []string{}
		for p, fm := range rmh.files {
			if classOf(p, fm.Size) == class {
				sorted = append(sorted, p)
			}
		}
		slices.Sort(sorted)
		rmh.classPaths[class] = sorted
	}
	maxFiles, maxBytes := s.prefetchBudget()
	paths := pickPrefetch(sorted, rmh.files, rmh.prefetchQueued, skip, maxFiles, maxBytes)
	if len(paths) == 0 {
		return
	}
	if s.prefetched == nil {
		s.prefetched = make(map[fileKey]*prefetchEntry)
	}
	if s.prefetchSem == nil {
		s.prefetchSem = make(chan struct{}, s.prefetchInFlight())
	}
	entries := make([]*prefetchEntry, len(paths))
	for i, p := range paths {
		rmh.prefetchQueued[p] = true
		e := &prefetchEntry{done: make(chan struct{})}
		s.prefetched[fileKey{rmh, p}] = e
		entries[i] = e
	}

	// The prefetch serves later GetFile calls, not this one, so it
	// mustn't end with this call's context.
	ctx = context.WithoutCancel(ctx)
	s.prefetchWG.Go(func() {
		for i, p := range paths {
			s.prefetchSem <- struct{}{}
			k, e := fileKey{rmh, p}, entries[i]
			s.mu.Lock()
			if s.prefetched[k] != e {
				// A GetFile took it before it started.
				s.mu.Unlock()
				<-s.prefetchSem
				continue
			}
			e.started = true
			s.mu.Unlock()
			s.prefetchWG.Go(func() {
				defer func() { <-s.prefetchSem }()
				s.prefetchOne(ctx, k, e)
			})
		}
	})
}

// prefetchBudget returns the most files, and bytes of them, that one
// GetFile's prefetch may queue.
func (s *Store) prefetchBudget() (files int, bytes int64) {
	return cmp.Or(s.prefetchBudgetFiles, defaultPrefetchBudgetFiles), cmp.Or(s.prefetchBudgetBytes, defaultPrefetchBudgetBytes)
}

// pickPrefetch returns the files to prefetch after a GetFile of skip, from
// sorted, the sorted paths of the files of skip's class: up to maxFiles of
// them, of up to maxBytes in all (by their sizes in files), that aren't skip
// or in queued. It picks those in skip's directory first, then those under it,
// then the rest, each in path order.
func pickPrefetch(sorted []string, files ModVersionMap, queued map[string]bool, skip string, maxFiles int, maxBytes int64) []string {
	var prefix string // of the paths in and under skip's directory
	if dir := path.Dir(skip); dir != "." {
		prefix = dir + "/"
	}
	// The paths in and under the directory are sorted[lo:hi].
	lo, _ := slices.BinarySearch(sorted, prefix)
	hi := lo
	for hi < len(sorted) && strings.HasPrefix(sorted[hi], prefix) {
		hi++
	}

	var picked []string
	var bytes int64
	// add picks p if it's wanted and fits, and reports whether to go on.
	add := func(p string) bool {
		if p == skip || queued[p] {
			return true
		}
		size := files[p].Size
		if bytes+size > maxBytes {
			return false
		}
		picked = append(picked, p)
		bytes += size
		return len(picked) < maxFiles
	}
	inDir := func(p string) bool { return !strings.Contains(p[len(prefix):], "/") }
	for _, p := range sorted[lo:hi] {
		if inDir(p) && !add(p) {
			return picked
		}
	}
	for _, p := range sorted[lo:hi] {
		if !inDir(p) && !add(p) {
			return picked
		}
	}
	for _, p := range sorted[:lo] {
		if !add(p) {
			return picked
		}
	}
	for _, p := range sorted[hi:] {
		if !add(p) {
			return picked
		}
	}
	return picked
}

// prefetchOne fetches the file k for its prefetch entry e. It does not retry
// on errors so that speculative prefetches do not amplify load during a store
// outage; if GetFile later needs the file, it will fetch and retry it directly.
func (s *Store) prefetchOne(ctx context.Context, k fileKey, e *prefetchEntry) {
	e.data, e.err = s.fetchFile(ctx, k.rmh, k.path, false)
	s.prefetchFetches.Add(1)

	s.mu.Lock()
	defer s.mu.Unlock()
	close(e.done)
	if s.prefetched[k] != e {
		return // taken by a GetFile while in flight
	}
	if e.err != nil {
		delete(s.prefetched, k)
		return
	}
	s.prefetchedBytes += int64(len(e.data))
	s.prefetchOrder = append(s.prefetchOrder, k)
	s.evictPrefetchedLocked()
}

// evictPrefetchedLocked drops the oldest prefetched files that no GetFile
// has taken until they fit in maxPrefetchedBytes. s.mu must be held.
func (s *Store) evictPrefetchedLocked() {
	limit := cmp.Or(s.maxPrefetchedBytes, maxPrefetchedBytes)
	for s.prefetchedBytes > limit && len(s.prefetchOrder) > 0 {
		k := s.prefetchOrder[0]
		s.prefetchOrder = s.prefetchOrder[1:]
		e, ok := s.prefetched[k]
		if !ok || !e.started {
			continue
		}
		select {
		case <-e.done:
		default:
			continue // still in flight; not counted in prefetchedBytes
		}
		delete(s.prefetched, k)
		s.prefetchedBytes -= int64(len(e.data))
		s.prefetchEvictions.Add(1)
	}
	// Taken entries leave their keys in prefetchOrder; drop them when
	// they're most of it, so it doesn't grow without bound.
	if len(s.prefetchOrder) > 1024 && len(s.prefetchOrder) > 2*len(s.prefetched) {
		s.prefetchOrder = slices.DeleteFunc(s.prefetchOrder, func(k fileKey) bool {
			_, ok := s.prefetched[k]
			return !ok
		})
	}
}
