// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package kernel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

func TestAsyncMFLoaderStartupError(t *testing.T) {
	// The bubble detects a missing mainMFStartWg completion as a deadlock,
	// without a timeout. This test does not depend on virtual time.
	synctest.Test(t, func(t *testing.T) {
		// A sub-page read limit fails before metadata or mainMF is loaded.
		pages := stateio.NewIOReader(bytes.NewReader(nil), 1, 1, 1)
		metadata := io.NopCloser(bytes.NewReader(nil))
		loader := NewAsyncMFLoader(metadata, pages, nil, nil)
		loader.PrefetchAll()

		startErr := loader.WaitMainMFStart()
		if startErr == nil {
			t.Fatal("WaitMainMFStart() succeeded with a sub-page read limit")
		}
		if err := loader.WaitMetadata(); err != startErr {
			t.Errorf("WaitMetadata() = %v, want %v", err, startErr)
		}
		if err := loader.Wait(); err != startErr {
			t.Errorf("Wait() = %v, want %v", err, startErr)
		}
		loader.PrefetchAll()
	})
}

// closeCountingReader tracks release of an in-memory pages file source.
type closeCountingReader struct {
	*bytes.Reader
	closed atomic.Bool
}

func (r *closeCountingReader) Close() error {
	r.closed.Store(true)
	return nil
}

// Abort must release a demand loader that is still waiting for private
// MemoryFiles, as when restore fails before they are registered.
func TestAsyncMFLoaderAbortReleasesDemandLoader(t *testing.T) {
	dir := t.TempDir()
	opts := pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionManual,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
		DecommitOnDestroy:       false,
	}
	newFile := func(name string) (*pgalloc.MemoryFile, error) {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		return pgalloc.NewMemoryFile(f, opts)
	}
	orig, err := newFile("source")
	if err != nil {
		t.Fatal(err)
	}
	fr, err := orig.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	// A committed page keeps the loader alive until it is canceled.
	data, err := orig.MapInternal(fr, hostarch.ReadWrite)
	if err != nil {
		t.Fatal(err)
	}
	data.Head().ToSlice()[0] = 1
	var metadata, pages bytes.Buffer
	saved := make(chan error, 1)
	apfs, err := pgalloc.StartAsyncPagesFileSave(stateio.NewIOWriter(&pages, hostarch.PageSize, 1, 1), func(err error) { saved <- err })
	if err != nil {
		t.Fatal(err)
	}
	if err := orig.SaveTo(context.Background(), &metadata, &pgalloc.SaveOpts{PagesFile: apfs}); err != nil {
		t.Fatal(err)
	}
	apfs.MemoryFilesDone()
	select {
	case err := <-saved:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("save timed out")
	}
	orig.DecRef(fr)
	orig.Destroy()

	mf, err := newFile("target")
	if err != nil {
		t.Fatal(err)
	}
	reader := &closeCountingReader{Reader: bytes.NewReader(pages.Bytes())}
	loader := NewAsyncMFLoaderWithOptions(io.NopCloser(&metadata), stateio.NewIOReader(reader, hostarch.PageSize, 1, 1), mf, nil, pgalloc.AsyncPagesFileLoadOptions{})
	if err := loader.WaitMainMFStart(); err != nil {
		t.Fatal(err)
	}

	aborted := make(chan error, 1)
	go func() {
		loader.Abort()
		loader.Abort()
		aborted <- loader.Wait()
	}()
	select {
	case err := <-aborted:
		if err == nil {
			t.Fatal("Wait() succeeded after Abort()")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Abort() did not release the loader waiting for private MemoryFiles")
	}
	if !reader.closed.Load() {
		t.Fatal("aborted loader retained the pages file source")
	}
	if _, err := mf.MapInternal(fr, hostarch.Read); !errors.Is(err, linuxerr.EIO) {
		t.Fatalf("MapInternal() after Abort() = %v, want EIO", err)
	}
	mf.DecRef(fr)
	mf.Destroy()
}

func TestCheckpointRegistrationDuringNotification(t *testing.T) {
	var k Kernel
	w := &k.CheckpointWait
	w.k = &k
	gen := CheckpointGeneration{Count: 1}
	wantErr := errors.New("checkpoint failed")
	type result struct {
		gen CheckpointGeneration
		err error
	}
	results := make(chan result, 2)
	registered := make(chan any, 1)
	notified := make(chan struct{})

	// Hold the generation lock as a checkpoint producer does. Registration
	// must not hold the waiters lock while waiting to read this generation.
	k.checkpointMu.Lock()
	k.checkpointGen = gen
	go func() {
		registered <- w.Register(func(gen CheckpointGeneration, err error) {
			results <- result{gen, err}
		}, gen.Count)
	}()
	go func() {
		for {
			w.mu.Lock()
			pending := len(w.waiters) != 0
			w.mu.Unlock()
			if pending {
				break
			}
			runtime.Gosched()
		}
		w.signal(gen, wantErr)
		close(notified)
	}()

	// Mutex contention is not durably blocking in synctest, so its clock
	// cannot advance a watchdog when the original lock inversion occurs.
	// Use a real-time deadline to release both goroutines on that failure.
	var blocked bool
	select {
	case <-notified:
	case <-time.After(5 * time.Second):
		blocked = true
	}
	// Release the generation lock even on failure, so the original lock
	// inversion cannot strand either goroutine during test cleanup.
	k.checkpointMu.Unlock()
	key := <-registered
	<-notified
	w.Unregister(key)
	if blocked {
		t.Fatal("checkpoint notification blocked on registration")
	}
	if len(results) != 1 {
		t.Fatalf("got %d callbacks, want 1", len(results))
	}
	if got := <-results; got.gen != gen || got.err != wantErr {
		t.Fatalf("callback = (%+v, %v), want (%+v, %v)", got.gen, got.err, gen, wantErr)
	}
}
