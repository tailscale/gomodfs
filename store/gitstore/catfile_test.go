// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package gitstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tailscale/gomodfs/stats"
)

// newTestStorage returns a Storage of a new, empty git repo, whose cat-file
// --batch process exits after idle without requests.
func newTestStorage(t *testing.T, idle time.Duration) *Storage {
	t.Helper()
	d := &Storage{
		GitRepo:     t.TempDir(),
		Stats:       &stats.Stats{},
		catFileIdle: idle,
	}
	if err := d.git("init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	t.Cleanup(func() { d.StopGitHelperProcess() })
	return d
}

// catFileStarts returns how many times d has started a cat-file --batch
// process.
func catFileStarts(d *Storage) int {
	if s := d.Stats.Clone()["gitstore.cat-file-batch"]; s != nil {
		return int(s.Started)
	}
	return 0
}

// waitCatFileStopped waits for d's cat-file --batch process to exit.
func waitCatFileStopped(t *testing.T, d *Storage) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		d.mu.Lock()
		running := d.catFileBatchRunning
		d.mu.Unlock()
		if !running {
			return
		}
	}
	t.Fatal("cat-file --batch process still running")
}

const missingHash = "0123456789012345678901234567890123456789"

func TestCatFileBatchStaysStoppedWhenIdle(t *testing.T) {
	const idle = 20 * time.Millisecond
	d := newTestStorage(t, idle)
	// A deadline, so that a request that's never served fails the test
	// rather than hanging it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := d.getObject(ctx, missingHash, anyType); !errors.Is(err, errMissing) {
		t.Fatalf("getObject error = %v; want errMissing", err)
	}
	waitCatFileStopped(t, d)
	time.Sleep(20 * idle)
	if got := catFileStarts(d); got != 1 {
		t.Fatalf("after idling, cat-file --batch started %d times; want 1", got)
	}

	// The next request starts it again.
	if _, err := d.getObject(ctx, missingHash, anyType); !errors.Is(err, errMissing) {
		t.Fatalf("getObject after idle error = %v; want errMissing", err)
	}
	if got := catFileStarts(d); got != 2 {
		t.Fatalf("cat-file --batch started %d times; want 2", got)
	}
}

func TestCatFileBatchRestartsForPendingRequest(t *testing.T) {
	d := newTestStorage(t, time.Minute)

	// As if a request came in while the process was exiting: it was queued,
	// but no new process was started for it, as one was still running.
	req := objRequest{rev: missingHash, res: make(chan objResponse, 1)}
	d.mu.Lock()
	d.catFileBatchRunning = true
	d.pendReq = append(d.pendReq, req)
	d.mu.Unlock()
	d.noteCatFileBatchDone(nil, true)

	select {
	case res := <-req.res:
		if !errors.Is(res.err, errMissing) {
			t.Fatalf("pending request error = %v; want errMissing", res.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("pending request not served after the process exited")
	}
}

func TestCatFileBatchFailsPendingWhenStartFails(t *testing.T) {
	d := newTestStorage(t, time.Minute)
	startErr := errors.New("can't start git")
	req := objRequest{rev: missingHash, res: make(chan objResponse, 1)}
	d.mu.Lock()
	d.catFileBatchRunning = true
	d.pendReq = append(d.pendReq, req)
	d.mu.Unlock()
	d.noteCatFileBatchDone(startErr, false)

	select {
	case res := <-req.res:
		if !errors.Is(res.err, startErr) {
			t.Fatalf("pending request error = %v; want %v", res.err, startErr)
		}
	default:
		t.Fatal("pending request not failed when the process couldn't start")
	}
	if got := catFileStarts(d); got != 0 {
		t.Fatalf("cat-file --batch started %d times; want 0", got)
	}
}

func TestGetObjectInvalidRev(t *testing.T) {
	tests := []struct {
		name string
		rev  string
	}{
		{"newline", "HEAD\n" + missingHash},
		{"carriage_return", "HEAD\r"},
		{"nul", "HEAD\x00"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newTestStorage(t, time.Minute)
			_, err := d.getObject(t.Context(), tt.rev, anyType)
			if !errors.Is(err, errInvalidRev) {
				t.Fatalf("getObject error = %v; want errInvalidRev", err)
			}
			if got := catFileStarts(d); got != 0 {
				t.Errorf("cat-file --batch started %d times; want 0", got)
			}
		})
	}
}

func TestGetObjectMissingEndsSpan(t *testing.T) {
	d := &Storage{
		GitRepo: t.TempDir(),
		Stats:   &stats.Stats{},
	}
	if err := d.git("init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	t.Cleanup(func() { d.StopGitHelperProcess() })

	const op = "gitstore.cat-file-batch.request"
	for range 3 {
		_, err := d.getObject(context.Background(), "0123456789012345678901234567890123456789", anyType)
		if !errors.Is(err, errMissing) {
			t.Fatalf("getObject error = %v; want errMissing", err)
		}
	}
	got := d.Stats.Clone()[op]
	if got == nil {
		t.Fatalf("no %q stats", op)
	}
	if got.Started != 3 || got.Ended != 3 || got.Errs != 0 {
		t.Errorf("%q stats = Started %d, Ended %d, Errs %d; want 3, 3, 0", op, got.Started, got.Ended, got.Errs)
	}
}
