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

package pgalloc

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	pgallocpb "gvisor.dev/gvisor/pkg/sentry/pgalloc/pgalloc_metadata_go_proto"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// openSaveTestFile returns a file in dir, or a memfd if dir is empty.
func openSaveTestFile(tb testing.TB, dir string) *os.File {
	tb.Helper()
	if dir == "" {
		fd, err := memutil.CreateMemFD("pgalloc-save-test", 0)
		if err != nil {
			tb.Fatalf("CreateMemFD: %v", err)
		}
		return os.NewFile(uintptr(fd), "pgalloc-save-test")
	}
	file, err := os.CreateTemp(dir, "pgalloc-save-test")
	if err != nil {
		tb.Fatalf("CreateTemp: %v", err)
	}
	return file
}

func newSaveTestMemoryFileWithOpts(t *testing.T, dir string, opts MemoryFileOpts) *MemoryFile {
	t.Helper()
	opts.DelayedEviction = DelayedEvictionDisabled
	opts.MemoryAccounting = MemoryAccountingDisabled
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
		return openSaveTestFile(t, dir), nil
	}, opts)
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)
	return f
}

// newSaveTestMemoryFile returns a MemoryFile backed by files in dir, or by
// memfds if dir is empty.
func newSaveTestMemoryFile(t *testing.T, dir string, diskBacked bool) *MemoryFile {
	t.Helper()
	return newSaveTestMemoryFileWithOpts(t, dir, MemoryFileOpts{DiskBackedFile: diskBacked})
}

func allocateSaveTestPages(t *testing.T, f *MemoryFile) memmap.FileRange {
	t.Helper()
	mr := memmap.Uint64Range{0, 16 * uint64(hostarch.PageSize)}
	fr, err := f.Allocate(noopFileMappingSpace{}, mr, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	t.Cleanup(func() { f.RemoveFileMapping(noopFileMappingSpace{}, mr, fr.Start) })
	return fr
}

// writeMappedPage writes b to byte 17 of the given page through f's mapping
// rather than with pwrite(2), so the page stays dirty in the page cache.
func writeMappedPage(f *MemoryFile, fr memmap.FileRange, page int, b byte) {
	start := fr.Start + uint64(page)*uint64(hostarch.PageSize)
	f.forEachMappingSlice(memmap.FileRange{Start: start, End: start + uint64(hostarch.PageSize)}, func(bs []byte) {
		bs[17] = b
	})
}

func pwritePage(t *testing.T, f *MemoryFile, fr memmap.FileRange, page int, b byte) {
	t.Helper()
	buf := make([]byte, hostarch.PageSize)
	buf[17] = b
	if _, err := unix.Pwrite(int(f.File().Fd()), buf, int64(fr.Start)+int64(page*int(hostarch.PageSize))); err != nil {
		t.Fatalf("Pwrite page %d: %v", page, err)
	}
}

func TestHostFileDataSeeker(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", true /* diskBacked */)
	fr := allocateSaveTestPages(t, f)
	pwritePage(t, f, fr, 2, 1)
	pwritePage(t, f, fr, 3, 1)
	pwritePage(t, f, fr, 9, 1)
	pwritePage(t, f, fr, 12, 0)
	page := func(n uint64) uint64 { return fr.Start + n*uint64(hostarch.PageSize) }
	d := f.newHostFileDataSeeker()
	if d == nil {
		t.Fatal("newHostFileDataSeeker returned nil for a disk-backed file on tmpfs")
	}
	for _, call := range []struct {
		off  uint64
		want memmap.FileRange
	}{
		{off: page(0), want: memmap.FileRange{page(2), page(4)}},
		{off: page(3), want: memmap.FileRange{page(3), page(4)}},
		{off: page(4), want: memmap.FileRange{page(9), page(10)}},
		{off: page(10), want: memmap.FileRange{page(12), page(13)}},
		{off: page(13), want: memmap.FileRange{f.TotalSize(), f.TotalSize()}},
		{off: page(15), want: memmap.FileRange{f.TotalSize(), f.TotalSize()}},
	} {
		got, err := d.dataAtOrAfter(call.off)
		if err != nil || got != call.want {
			t.Errorf("dataAtOrAfter(%#x): got (%v, %v), want (%v, nil)", call.off, got, err, call.want)
		}
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe: %v", err)
	}
	w.Close()
	pipeMemFile := &MemoryFile{
		file: r,
		opts: MemoryFileOpts{DiskBackedFile: true},
	}
	if d := pipeMemFile.newHostFileDataSeeker(); d != nil {
		t.Errorf("newHostFileDataSeeker returned %v for a disk-backed file on pipefs, want nil", d)
	}
	r.Close()
	if d := pipeMemFile.newHostFileDataSeeker(); d != nil {
		t.Errorf("newHostFileDataSeeker returned %v for a closed file, want nil", d)
	}

	noSeekMemFile := newSaveTestMemoryFileWithOpts(t, "", MemoryFileOpts{DisableSeekData: true})
	if d := noSeekMemFile.newHostFileDataSeeker(); d != nil {
		t.Errorf("newHostFileDataSeeker() = %v, want nil when DisableSeekData is true", d)
	}
	noSeekDiskMemFile := newSaveTestMemoryFileWithOpts(t, "", MemoryFileOpts{
		DiskBackedFile:  true,
		DisableSeekData: true,
	})
	if d := noSeekDiskMemFile.newHostFileDataSeeker(); d != nil {
		t.Errorf("newHostFileDataSeeker() = %v, want nil for disk-backed file when DisableSeekData is true", d)
	}
}

func TestSaveToPreservesContents(t *testing.T) {
	for _, tc := range []struct {
		name            string
		diskBacked      bool
		disableSeekData bool
		exclude         bool
		wantCommitted   uint64
	}{
		{name: "memfd", wantCommitted: 3 * uint64(hostarch.PageSize)},
		{name: "memfd_without_seek_data", disableSeekData: true, wantCommitted: 3 * uint64(hostarch.PageSize)},
		{name: "memfd excluding committed zero pages", exclude: true, wantCommitted: 2 * uint64(hostarch.PageSize)},
		{name: "disk-backed", diskBacked: true, wantCommitted: 3 * uint64(hostarch.PageSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dir string
			if tc.diskBacked {
				dir = t.TempDir()
			}
			f := newSaveTestMemoryFileWithOpts(t, dir, MemoryFileOpts{
				DiskBackedFile:  tc.diskBacked,
				DisableSeekData: tc.disableSeekData,
			})
			fr := allocateSaveTestPages(t, f)
			pwritePage(t, f, fr, 2, 1)
			pwritePage(t, f, fr, 13, 2)
			if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{}); err != nil {
				t.Fatalf("first SaveTo: %v", err)
			}
			pwritePage(t, f, fr, 9, 0)
			pwritePage(t, f, fr, 13, 0)
			writeMappedPage(f, fr, 5, 3)
			want := make([]byte, fr.Length())
			want[2*hostarch.PageSize+17] = 1
			want[5*hostarch.PageSize+17] = 3

			scanMode := ZeroPagesScanUncommitted
			if tc.exclude {
				scanMode = ZeroPagesScanAll
			}
			var checkpoint bytes.Buffer
			if err := f.SaveTo(context.Background(), &checkpoint, &SaveOpts{ZeroPagesScan: scanMode}); err != nil {
				t.Fatalf("SaveTo: %v", err)
			}
			if got := f.knownCommittedBytes; got != tc.wantCommitted {
				t.Errorf("knownCommittedBytes: got %d, want %d", got, tc.wantCommitted)
			}

			restored := newSaveTestMemoryFile(t, dir, tc.diskBacked)
			if err := restored.LoadFrom(context.Background(), &checkpoint, &LoadOpts{}); err != nil {
				t.Fatalf("LoadFrom: %v", err)
			}
			t.Cleanup(func() {
				restored.RemoveFileMapping(noopFileMappingSpace{}, memmap.Uint64Range{0, fr.Length()}, fr.Start)
			})
			restored.forEachMappingSlice(fr, func(bs []byte) {
				if !bytes.Equal(bs, want) {
					t.Error("restored contents differ from saved contents")
				}
			})
		})
	}
}

func saveTestPageFiles(t *testing.T, f *MemoryFile, exclude bool) ([]byte, []byte) {
	t.Helper()
	var metadata bytes.Buffer
	var pages bytes.Buffer
	saveDone := make(chan error, 1)
	apfs, err := StartAsyncPagesFileSave(
		stateio.NewIOWriter(&pages, uint64(hostarch.PageSize), 1 /* maxRanges */, 2 /* maxParallel */),
		func(err error) { saveDone <- err },
	)
	if err != nil {
		t.Fatalf("StartAsyncPagesFileSave: %v", err)
	}
	scanMode := ZeroPagesScanUncommitted
	if exclude {
		scanMode = ZeroPagesScanAll
	}
	saveErr := f.SaveTo(context.Background(), &metadata, &SaveOpts{
		PageStorage:   PageStorageDensePagesFile,
		PagesFile:     apfs,
		ZeroPagesScan: scanMode,
	})
	apfs.MemoryFilesDone()
	asyncErr := <-saveDone
	if saveErr != nil {
		t.Fatalf("SaveTo: %v", saveErr)
	}
	if asyncErr != nil {
		t.Fatalf("asynchronous page save: %v", asyncErr)
	}
	if got, want := uint64(pages.Len()), f.knownCommittedBytes; got != want {
		t.Fatalf("pages file length is %d, want %d", got, want)
	}
	return metadata.Bytes(), pages.Bytes()
}

func TestAsyncSaveToPreservesContents(t *testing.T) {
	for _, tc := range []struct {
		name          string
		diskBacked    bool
		exclude       bool
		wantCommitted uint64
	}{
		{name: "memfd", wantCommitted: 2 * uint64(hostarch.PageSize)},
		{name: "memfd excluding committed zero pages", exclude: true, wantCommitted: uint64(hostarch.PageSize)},
		{name: "disk-backed", diskBacked: true, wantCommitted: 2 * uint64(hostarch.PageSize)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dir string
			if tc.diskBacked {
				dir = t.TempDir()
			}
			f := newSaveTestMemoryFile(t, dir, tc.diskBacked)
			fr := allocateSaveTestPages(t, f)
			pwritePage(t, f, fr, 2, 1)
			pwritePage(t, f, fr, 13, 2)

			saveTestPageFiles(t, f, false)
			pwritePage(t, f, fr, 9, 0)
			pwritePage(t, f, fr, 13, 0)
			want := make([]byte, fr.Length())
			want[2*hostarch.PageSize+17] = 1
			metadata, pages := saveTestPageFiles(t, f, tc.exclude)
			if got := f.knownCommittedBytes; got != tc.wantCommitted {
				t.Errorf("knownCommittedBytes: got %d, want %d", got, tc.wantCommitted)
			}

			restored := newSaveTestMemoryFile(t, dir, tc.diskBacked)
			loadDone := make(chan error, 1)
			apfl, err := StartAsyncPagesFileLoad(
				stateio.NewIOReader(bytes.NewReader(pages), uint64(hostarch.PageSize), 1 /* maxRanges */, 2 /* maxParallel */),
				func(err error) { loadDone <- err },
				nil,
				AsyncPagesFileLoadOpts{},
			)
			if err != nil {
				t.Fatalf("StartAsyncPagesFileLoad: %v", err)
			}
			loadErr := restored.LoadFrom(context.Background(), bytes.NewReader(metadata), &LoadOpts{PageStorage: PageStorageDensePagesFile, PagesFile: apfl})
			apfl.MemoryFilesDone()
			asyncErr := <-loadDone
			if loadErr != nil {
				t.Fatalf("LoadFrom: %v", loadErr)
			}
			if asyncErr != nil {
				t.Fatalf("asynchronous page load: %v", asyncErr)
			}
			t.Cleanup(func() {
				restored.RemoveFileMapping(noopFileMappingSpace{}, memmap.Uint64Range{0, fr.Length()}, fr.Start)
			})
			restored.forEachMappingSlice(fr, func(bs []byte) {
				if !bytes.Equal(bs, want) {
					t.Error("restored contents differ from saved contents")
				}
			})
		})
	}
}

// TestSaveToExitAfterSaving checks that SaveTo leaves zero pages that are
// committed on the host in place only if the sentry exits after saving.
func TestSaveToExitAfterSaving(t *testing.T) {
	for _, tc := range []struct {
		name            string
		exitAfterSaving bool
		disableSeekData bool
		wantDecommitted bool
	}{
		{name: "resume", wantDecommitted: true},
		{name: "exit after saving", exitAfterSaving: true},
		{name: "exit_after_saving_without_seek_data", exitAfterSaving: true, disableSeekData: true, wantDecommitted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSaveTestMemoryFileWithOpts(t, "", MemoryFileOpts{DisableSeekData: tc.disableSeekData})
			fr := allocateSaveTestPages(t, f)
			pwritePage(t, f, fr, 2, 1)
			pwritePage(t, f, fr, 5, 0)
			if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{ExitAfterSaving: tc.exitAfterSaving}); err != nil {
				t.Fatalf("SaveTo: %v", err)
			}
			if got, want := f.knownCommittedBytes, uint64(hostarch.PageSize); got != want {
				t.Errorf("knownCommittedBytes: got %d, want %d", got, want)
			}
			off := int64(fr.Start) + 5*int64(hostarch.PageSize)
			data, err := unix.Seek(int(f.File().Fd()), off, unix.SEEK_DATA)
			if err != nil && err != unix.ENXIO {
				t.Fatalf("lseek(SEEK_DATA): %v", err)
			}
			if decommitted := err == unix.ENXIO || data != off; decommitted != tc.wantDecommitted {
				t.Errorf("zero page decommitted: got %t, want %t", decommitted, tc.wantDecommitted)
			}
		})
	}
}

// BenchmarkSaveToCommittedZeroPages measures SaveTo for a 256 MiB MemoryFile
// whose pages are all committed, with one of every 16 pages nonzero.
func BenchmarkSaveToCommittedZeroPages(b *testing.B) {
	const size = 256 << 20
	for _, bc := range []struct {
		name            string
		exitAfterSaving bool
	}{
		{name: "resume"},
		{name: "exit-after-saving", exitAfterSaving: true},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.SetBytes(size)
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				f, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
					fd, err := memutil.CreateMemFD("pgalloc-save-bench", 0)
					if err != nil {
						return nil, err
					}
					return os.NewFile(uintptr(fd), "pgalloc-save-bench"), nil
				}, MemoryFileOpts{
					DelayedEviction:  DelayedEvictionDisabled,
					MemoryAccounting: MemoryAccountingDisabled,
				})
				if err != nil {
					b.Fatalf("NewMemoryFile: %v", err)
				}
				sizeMR := memmap.Uint64Range{0, size}
				fr, err := f.Allocate(noopFileMappingSpace{}, sizeMR, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
				if err != nil {
					b.Fatalf("Allocate: %v", err)
				}
				page := 0
				f.forEachMappingSlice(fr, func(bs []byte) {
					for off := 0; off < len(bs); off += int(hostarch.PageSize) {
						if page%16 == 0 {
							bs[off] = 1
						} else {
							bs[off] = 0
						}
						page++
					}
				})
				b.StartTimer()
				if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{ExitAfterSaving: bc.exitAfterSaving}); err != nil {
					b.Fatalf("SaveTo: %v", err)
				}
				b.StopTimer()
				f.RemoveFileMapping(noopFileMappingSpace{}, sizeMR, fr.Start)
				f.Destroy()
			}
		})
	}
}

// BenchmarkSaveToDiskBacked measures SaveTo for a 256 MiB disk-backed
// MemoryFile with 1% or all of its pages written through its mapping.
func BenchmarkSaveToDiskBacked(b *testing.B) {
	const size = 256 << 20
	pages := size / int(hostarch.PageSize)
	dir := b.TempDir()
	for _, bc := range []struct {
		file    string
		dir     string
		percent int
	}{
		{file: "memfd", percent: 1},
		{file: "memfd", percent: 100},
		{file: "tempdir", dir: dir, percent: 1},
		{file: "tempdir", dir: dir, percent: 100},
	} {
		b.Run(fmt.Sprintf("file=%s/written=%dpct", bc.file, bc.percent), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				f, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
					return openSaveTestFile(b, bc.dir), nil
				}, MemoryFileOpts{
					DelayedEviction:   DelayedEvictionDisabled,
					MemoryAccounting:  MemoryAccountingDisabled,
					DiskBackedFile:    true,
					DecommitOnDestroy: true,
				})
				if err != nil {
					b.Fatalf("NewMemoryFile: %v", err)
				}
				sizeMR := memmap.Uint64Range{0, size}
				fr, err := f.Allocate(noopFileMappingSpace{}, sizeMR, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
				if err != nil {
					b.Fatalf("Allocate: %v", err)
				}
				for page := 0; page < pages; page += 100 / bc.percent {
					writeMappedPage(f, fr, page, 1)
				}
				b.StartTimer()
				if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{}); err != nil {
					b.Fatalf("SaveTo: %v", err)
				}
				b.StopTimer()
				f.RemoveFileMapping(noopFileMappingSpace{}, sizeMR, fr.Start)
				f.Destroy()
			}
		})
	}
}

// shortPageBatch returns each set of queued reads together. If one is short,
// put it between the successful reads so that they straddle the error.
type shortPageBatch struct {
	stateio.AsyncReader
	queued int
	sizes  []uint64
}

func (r *shortPageBatch) AddRead(id int, off int64, file stateio.DestinationFile, fr memmap.FileRange, dst []byte) {
	r.queued++
	r.AsyncReader.AddRead(id, off, file, fr, dst)
}

func (r *shortPageBatch) AddReadv(id int, off int64, size uint64, file stateio.DestinationFile, frs []memmap.FileRange, dst []unix.Iovec) {
	r.queued++
	r.AsyncReader.AddReadv(id, off, size, file, frs, dst)
}

func (r *shortPageBatch) Wait(cs []stateio.Completion, _ int) ([]stateio.Completion, error) {
	cs, err := r.AsyncReader.Wait(cs, r.queued)
	r.queued = 0
	if len(cs) == 3 {
		for i, c := range cs {
			if c.Err != nil {
				cs[1], cs[i] = cs[i], cs[1]
				break
			}
		}
		r.sizes = []uint64{cs[0].N, cs[1].N, cs[2].N}
	}
	return cs, err
}

func TestAsyncLoadShortRead(t *testing.T) {
	page := uint64(hostarch.PageSize)
	src := newSaveTestMemoryFile(t, "", false)
	fr := allocateSaveTestPages(t, src)
	for i := range 3 {
		pwritePage(t, src, fr, i, 1)
	}
	meta, pages := saveTestPageFiles(t, src, false)
	reader := &shortPageBatch{AsyncReader: stateio.NewIOReader(bytes.NewReader(pages[:2*page+1]), page, 1, 3)}
	done := make(chan error, 1)
	loader, err := StartAsyncPagesFileLoad(reader, func(err error) { done <- err }, nil, AsyncPagesFileLoadOpts{})
	if err != nil {
		t.Fatal(err)
	}
	dst := newSaveTestMemoryFile(t, "", false)
	err = dst.LoadFrom(t.Context(), bytes.NewReader(meta), &LoadOpts{PageStorage: PageStorageDensePagesFile, PagesFile: loader})
	loader.MemoryFilesDone()
	loadErr := <-done
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dst.RemoveFileMapping(noopFileMappingSpace{}, memmap.Uint64Range{0, fr.Length()}, fr.Start) })
	if got, want := loadErr, linuxerr.EIO; got != want {
		t.Fatalf("page loader: got %v, want %v", got, want)
	}
	if got, want := reader.sizes, []uint64{page, 1, page}; !slices.Equal(got, want) {
		t.Fatalf("page reads: got %v, want %v", got, want)
	}
	if !dst.HasUniqueRef(fr) {
		t.Error("page loader still holds a reference after reporting EIO")
	}
}

type trackingFileMappingSpace struct {
	readOnly map[memmap.Uint64Range]bool
}

func newTrackingFileMappingSpace() *trackingFileMappingSpace {
	return &trackingFileMappingSpace{readOnly: make(map[memmap.Uint64Range]bool)}
}

func (s *trackingFileMappingSpace) BeginFileMappingReadOnly(mr memmap.Uint64Range, _ memmap.File, _ memmap.FileRange) error {
	s.readOnly[mr] = true
	return nil
}

func (s *trackingFileMappingSpace) EndFileMappingReadOnly(mr memmap.Uint64Range, _ memmap.File, _ memmap.FileRange) {
	s.readOnly[mr] = false
}

func TestOverlayPushCopyUpAndRestore(t *testing.T) {
	dir := t.TempDir()
	var layerPaths []string
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, layer int) (*os.File, error) {
		p := fmt.Sprintf("%s/layer.%d", dir, layer)
		file, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		layerPaths = append(layerPaths, p)
		return file, nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingDisabled,
		// Copy up in 4-page units.
		CopyUpAlignShift: hostarch.PageShift + 2,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)

	fms := newTrackingFileMappingSpace()
	const numPages = 8
	pageSize := uint64(hostarch.PageSize)
	mr := memmap.Uint64Range{0, numPages * pageSize}
	fr, err := f.Allocate(fms, mr, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	t.Cleanup(func() { f.RemoveFileMapping(fms, mr, fr.Start) })

	// Populate pages 1, 2, and 6 in layer 0.
	pwritePage(t, f, fr, 1, 11)
	pwritePage(t, f, fr, 2, 22)
	pwritePage(t, f, fr, 6, 66)

	// Save with PageStorageManual and ZeroPagesScanNone, then push layer 1.
	var meta1 bytes.Buffer
	if err := f.SaveTo(context.Background(), &meta1, &SaveOpts{
		PageStorage:     PageStorageManual,
		ZeroPagesScan:   ZeroPagesScanNone,
		ExitAfterSaving: false,
	}); err != nil {
		t.Fatalf("SaveTo layer 0: %v", err)
	}
	saved1 := f.SavedLayers()
	if len(saved1) != 1 || len(layerPaths) != 1 {
		t.Fatalf("after save: saved=%v layerPaths=%v", saved1, layerPaths)
	}
	if err := f.PushUpperLayer(saved1[len(saved1)-1]); err != nil {
		t.Fatalf("PushUpperLayer layer 0: %v", err)
	}
	if len(layerPaths) != 2 {
		t.Fatalf("after push: layerPaths=%v", layerPaths)
	}
	if !fms.readOnly[mr] {
		t.Errorf("mapping %v was not marked read-only on layer push", mr)
	}

	// Writable MapInternal and DataFDs on lower-layer pages must return CallMakeFileMappingsWritableError.
	page1FR := memmap.FileRange{fr.Start + pageSize, fr.Start + 2*pageSize}
	if _, _, err := f.MapInternal(page1FR, fr, hostarch.ReadWrite); err != (memmap.CallMakeFileMappingsWritableError{}) {
		t.Fatalf("MapInternal(ReadWrite) on lower layer: got %v, want CallMakeFileMappingsWritableError", err)
	}
	if _, err := f.DataFDs(page1FR, fr, hostarch.ReadWrite); err != (memmap.CallMakeFileMappingsWritableError{}) {
		t.Fatalf("DataFDs(ReadWrite) on lower layer: got %v, want CallMakeFileMappingsWritableError", err)
	}

	// Copy up page 1 with CopyUpAlignShift=PageShift+2 (4 pages: [0, 4*pageSize)).
	if err := f.MakeFileMappingsWritable(page1FR, fr); err != nil {
		t.Fatalf("MakeFileMappingsWritable: %v", err)
	}
	alignedMR := memmap.Uint64Range{0, 4 * pageSize}
	if ro, ok := fms.readOnly[alignedMR]; !ok || ro {
		t.Errorf("expected aligned MR %v to receive EndFileMappingReadOnly, got readOnly=%v", alignedMR, fms.readOnly)
	}

	// Mutate page 1 in the new upper layer and verify layer 0's file is untouched.
	start, bs, err := f.MapInternal(page1FR, memmap.FileRange{fr.Start, fr.Start + 4*pageSize}, hostarch.ReadWrite)
	if err != nil {
		t.Fatalf("MapInternal(ReadWrite) after copy-up: %v", err)
	}
	bs.DropFirst64(page1FR.Start - start).Head().ToSlice()[17] = 99

	// Page 6 is still on lower layer 0; read-only MapInternal and DataFDs must work across layers.
	readByte := func(mf *MemoryFile, page int) byte {
		pfr := memmap.FileRange{fr.Start + uint64(page)*pageSize, fr.Start + uint64(page+1)*pageSize}
		st, seq, err := mf.MapInternal(pfr, fr, hostarch.Read)
		if err != nil {
			t.Fatalf("MapInternal(Read) page %d: %v", page, err)
		}
		return seq.DropFirst64(pfr.Start - st).Head().ToSlice()[17]
	}
	if got := readByte(f, 1); got != 99 {
		t.Errorf("page 1 in overlay: got %d, want 99", got)
	}
	if got := readByte(f, 2); got != 22 {
		t.Errorf("page 2 (copied-up neighbor): got %d, want 22", got)
	}
	if got := readByte(f, 6); got != 66 {
		t.Errorf("page 6 (lower layer): got %d, want 66", got)
	}
	fdrs, err := f.DataFDs(fr, fr, hostarch.Read)
	if err := memmap.CheckDataFDsResult(fr, fr, fdrs, err); err != nil {
		t.Fatalf("CheckDataFDsResult: %v", err)
	}

	// Verify layer 0 file still has byte 11 in page 1.
	layer0Buf := make([]byte, pageSize)
	l0f, err := os.Open(layerPaths[0])
	if err != nil {
		t.Fatalf("Open layer 0: %v", err)
	}
	if _, err := l0f.ReadAt(layer0Buf, int64(page1FR.Start)); err != nil {
		l0f.Close()
		t.Fatalf("ReadAt layer 0: %v", err)
	}
	l0f.Close()
	if layer0Buf[17] != 11 {
		t.Errorf("layer 0 mutated: got %d, want 11", layer0Buf[17])
	}

	// Save layer 1 with ExitAfterSaving=true, then restore with ReuseUpper=false and ReuseUpper=true.
	var meta2 bytes.Buffer
	if err := f.SaveTo(context.Background(), &meta2, &SaveOpts{
		PageStorage:     PageStorageManual,
		ExitAfterSaving: true,
	}); err != nil {
		t.Fatalf("SaveTo layer 1: %v", err)
	}
	saved2 := f.SavedLayers()
	if len(saved2) != 2 {
		t.Fatalf("expected 2 saved layers, got %v", saved2)
	}

	for _, reuseUpper := range []bool{false, true} {
		t.Run(fmt.Sprintf("ReuseUpper=%v", reuseUpper), func(t *testing.T) {
			l0, err := os.Open(layerPaths[0])
			if err != nil {
				t.Fatalf("Open layer 0: %v", err)
			}
			l1Flags := os.O_RDONLY
			if reuseUpper {
				l1Flags = os.O_RDWR
			}
			l1, err := os.OpenFile(layerPaths[1], l1Flags, 0)
			if err != nil {
				l0.Close()
				t.Fatalf("Open layer 1: %v", err)
			}
			restored, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
				return openSaveTestFile(t, ""), nil
			}, MemoryFileOpts{
				DelayedEviction:  DelayedEvictionDisabled,
				MemoryAccounting: MemoryAccountingDisabled,
				Restore:          true,
			})
			if err != nil {
				l0.Close()
				l1.Close()
				t.Fatalf("NewMemoryFile(Restore): %v", err)
			}
			t.Cleanup(restored.Destroy)

			rfms := newTrackingFileMappingSpace()
			restored.RestoreFileMapping(rfms, mr, fr.Start)
			t.Cleanup(func() { restored.RemoveFileMapping(rfms, mr, fr.Start) })

			if err := restored.LoadFrom(context.Background(), bytes.NewReader(meta2.Bytes()), &LoadOpts{
				PageStorage: PageStorageManual,
				ReuseUpper:  reuseUpper,
				Layers: []LoadLayer{
					{IDs: []string{saved2[0]}, File: l0},
					{IDs: []string{saved2[1]}, File: l1},
				},
			}); err != nil {
				t.Fatalf("LoadFrom(ReuseUpper=%v): %v", reuseUpper, err)
			}
			if got := readByte(restored, 1); got != 99 {
				t.Errorf("restored page 1: got %d, want 99", got)
			}
			if got := readByte(restored, 2); got != 22 {
				t.Errorf("restored page 2: got %d, want 22", got)
			}
			if got := readByte(restored, 6); got != 66 {
				t.Errorf("restored page 6: got %d, want 66", got)
			}
		})
	}
}

func TestOverlayPinBlocksLayerPush(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	fr := allocateSaveTestPages(t, f)
	page0 := memmap.FileRange{fr.Start, fr.Start + uint64(hostarch.PageSize)}
	pwritePage(t, f, fr, 0, 42)

	// Push layer 1 so page 0 is on a lower layer.
	if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{
		PageStorage:     PageStorageManual,
		ZeroPagesScan:   ZeroPagesScanNone,
		ExitAfterSaving: false,
	}); err != nil {
		t.Fatalf("SaveTo push: %v", err)
	}
	saved0 := f.SavedLayers()
	if err := f.PushUpperLayer(saved0[len(saved0)-1]); err != nil {
		t.Fatalf("PushUpperLayer 0: %v", err)
	}

	// PinPages on a lower-layer page must request MakeFileMappingsWritable.
	if err := f.PinPages(page0, 0); err != (memmap.CallMakeFileMappingsWritableError{}) {
		t.Fatalf("PinPages on lower layer: got %v, want CallMakeFileMappingsWritableError", err)
	}
	if err := f.MakeFileMappingsWritable(page0, fr); err != nil {
		t.Fatalf("MakeFileMappingsWritable: %v", err)
	}
	if err := f.PinPages(page0, 0); err != nil {
		t.Fatalf("PinPages after copy-up: %v", err)
	}

	// SaveTo still succeeds with pinned pages, but pushing a new upper layer
	// while pages are pinned must fail.
	if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{
		PageStorage:     PageStorageManual,
		ZeroPagesScan:   ZeroPagesScanNone,
		ExitAfterSaving: false,
	}); err != nil {
		t.Fatalf("SaveTo(PageStorageManual, ExitAfterSaving=false) with pinned page: %v", err)
	}
	saved1 := f.SavedLayers()
	if err := f.PushUpperLayer(saved1[len(saved1)-1]); err == nil {
		t.Fatal("PushUpperLayer succeeded with pinned page, want error")
	}

	// ExitAfterSaving=true is also allowed with pinned pages.
	if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{
		PageStorage:     PageStorageManual,
		ZeroPagesScan:   ZeroPagesScanNone,
		ExitAfterSaving: true,
	}); err != nil {
		t.Fatalf("SaveTo(ExitAfterSaving=true) with pinned page: %v", err)
	}

	// Unpinning unblocks pushing a new upper layer.
	f.UnpinPages(page0)
	if err := f.PushUpperLayer(saved1[len(saved1)-1]); err != nil {
		t.Fatalf("PushUpperLayer after UnpinPages: %v", err)
	}
}

func TestOverlayFlattenedLayersAndValidation(t *testing.T) {
	dir := t.TempDir()
	var layerPaths []string
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, layer int) (*os.File, error) {
		p := fmt.Sprintf("%s/layer.%d", dir, layer)
		file, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		layerPaths = append(layerPaths, p)
		return file, nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingDisabled,
		CopyUpAlignShift: hostarch.PageShift,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)

	fr := allocateSaveTestPages(t, f)
	pageSize := uint64(hostarch.PageSize)

	// Layer 0: page 0 = 10, page 1 = 11.
	pwritePage(t, f, fr, 0, 10)
	pwritePage(t, f, fr, 1, 11)
	if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{PageStorage: PageStorageManual, ZeroPagesScan: ZeroPagesScanNone, ExitAfterSaving: false}); err != nil {
		t.Fatalf("SaveTo 0: %v", err)
	}
	saved0 := f.SavedLayers()
	if err := f.PushUpperLayer(saved0[len(saved0)-1]); err != nil {
		t.Fatalf("PushUpperLayer 0: %v", err)
	}

	// Layer 1: overwrite page 1 = 21, write page 2 = 22.
	p1FR := memmap.FileRange{fr.Start + pageSize, fr.Start + 2*pageSize}
	p2FR := memmap.FileRange{fr.Start + 2*pageSize, fr.Start + 3*pageSize}
	if err := f.MakeFileMappingsWritable(p1FR, p1FR); err != nil {
		t.Fatalf("copy-up p1: %v", err)
	}
	if err := f.MakeFileMappingsWritable(p2FR, p2FR); err != nil {
		t.Fatalf("copy-up p2: %v", err)
	}
	pwritePage(t, f, fr, 1, 21)
	pwritePage(t, f, fr, 2, 22)
	if err := f.SaveTo(context.Background(), io.Discard, &SaveOpts{PageStorage: PageStorageManual, ZeroPagesScan: ZeroPagesScanNone, ExitAfterSaving: false}); err != nil {
		t.Fatalf("SaveTo 1: %v", err)
	}
	saved1 := f.SavedLayers()
	if err := f.PushUpperLayer(saved1[len(saved1)-1]); err != nil {
		t.Fatalf("PushUpperLayer 1: %v", err)
	}

	// Layer 2: write page 3 = 33, then save with ExitAfterSaving=true.
	p3FR := memmap.FileRange{fr.Start + 3*pageSize, fr.Start + 4*pageSize}
	if err := f.MakeFileMappingsWritable(p3FR, p3FR); err != nil {
		t.Fatalf("copy-up p3: %v", err)
	}
	pwritePage(t, f, fr, 3, 33)
	var meta bytes.Buffer
	if err := f.SaveTo(context.Background(), &meta, &SaveOpts{PageStorage: PageStorageManual, ZeroPagesScan: ZeroPagesScanNone, ExitAfterSaving: true}); err != nil {
		t.Fatalf("SaveTo 2: %v", err)
	}
	ids := f.SavedLayers()
	if len(ids) != 3 {
		t.Fatalf("expected 3 layer IDs, got %v", ids)
	}

	// Build a flattened file combining layers 0 and 1 (layer 1 shadows page 1).
	flatFile := openSaveTestFile(t, dir)
	if err := flatFile.Truncate(int64(f.TotalSize())); err != nil {
		t.Fatalf("Truncate flatFile: %v", err)
	}
	for li, pg := range []struct {
		layerIdx int
		page     int
	}{{0, 0}, {1, 1}, {1, 2}} {
		_ = li
		srcFile, err := os.Open(layerPaths[pg.layerIdx])
		if err != nil {
			t.Fatalf("Open layer %d: %v", pg.layerIdx, err)
		}
		buf := make([]byte, pageSize)
		off := int64(fr.Start + uint64(pg.page)*pageSize)
		if _, err := srcFile.ReadAt(buf, off); err != nil {
			srcFile.Close()
			t.Fatalf("ReadAt: %v", err)
		}
		srcFile.Close()
		if _, err := flatFile.WriteAt(buf, off); err != nil {
			t.Fatalf("WriteAt: %v", err)
		}
	}
	flatPath := flatFile.Name()
	flatFile.Close()

	// Non-consecutive IDs must be rejected.
	badRestored, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
		return openSaveTestFile(t, ""), nil
	}, MemoryFileOpts{DelayedEviction: DelayedEvictionDisabled, MemoryAccounting: MemoryAccountingDisabled, Restore: true})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(badRestored.Destroy)
	f02, _ := os.Open(flatPath)
	f1, _ := os.Open(layerPaths[1])
	if err := badRestored.LoadFrom(context.Background(), bytes.NewReader(meta.Bytes()), &LoadOpts{
		PageStorage: PageStorageManual,
		Layers: []LoadLayer{
			{IDs: []string{ids[0], ids[2]}, File: f02},
			{IDs: []string{ids[1]}, File: f1},
		},
	}); err == nil {
		t.Fatal("LoadFrom succeeded with non-consecutive flattened IDs, want error")
	}

	// Consecutive flattened IDs [ids[0], ids[1]] + layer 2 must succeed.
	restored, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
		return openSaveTestFile(t, ""), nil
	}, MemoryFileOpts{DelayedEviction: DelayedEvictionDisabled, MemoryAccounting: MemoryAccountingDisabled, Restore: true})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(restored.Destroy)
	flatRO, err := os.Open(flatPath)
	if err != nil {
		t.Fatalf("Open flatPath: %v", err)
	}
	l2RO, err := os.Open(layerPaths[2])
	if err != nil {
		flatRO.Close()
		t.Fatalf("Open layer 2: %v", err)
	}
	if err := restored.LoadFrom(context.Background(), bytes.NewReader(meta.Bytes()), &LoadOpts{
		PageStorage: PageStorageManual,
		Layers: []LoadLayer{
			{IDs: []string{ids[0], ids[1]}, File: flatRO},
			{IDs: []string{ids[2]}, File: l2RO},
		},
	}); err != nil {
		t.Fatalf("LoadFrom flattened: %v", err)
	}
	t.Cleanup(func() {
		restored.RemoveFileMapping(noopFileMappingSpace{}, memmap.Uint64Range{0, fr.Length()}, fr.Start)
	})

	for page, want := range []byte{10, 21, 22, 33} {
		pfr := memmap.FileRange{fr.Start + uint64(page)*pageSize, fr.Start + uint64(page+1)*pageSize}
		st, seq, err := restored.MapInternal(pfr, fr, hostarch.Read)
		if err != nil {
			t.Fatalf("MapInternal page %d: %v", page, err)
		}
		if got := seq.DropFirst64(pfr.Start - st).Head().ToSlice()[17]; got != want {
			t.Errorf("page %d: got %d, want %d", page, got, want)
		}
	}
}

func TestMetadataVersion1BackwardCompat(t *testing.T) {
	f := newSaveTestMemoryFile(t, "", false)
	fr := allocateSaveTestPages(t, f)
	pwritePage(t, f, fr, 1, 77)

	var ckpt bytes.Buffer
	if err := f.SaveTo(context.Background(), &ckpt, &SaveOpts{PageStorage: PageStorageInline}); err != nil {
		t.Fatalf("SaveTo: %v", err)
	}

	// Rewrite the marshaled MemoryFileMetadataProto header from version 2 to version 1.
	raw := ckpt.Bytes()
	metaLen := binary.LittleEndian.Uint64(raw[:8])
	var pb pgallocpb.MemoryFileMetadataProto
	if err := proto.Unmarshal(raw[8:8+metaLen], &pb); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	pb.Version = 1
	pb.Layers = nil
	for _, u := range pb.UnfreeSmall {
		u.Layer = 0
	}
	for _, u := range pb.UnfreeHuge {
		u.Layer = 0
	}
	v1Meta, err := proto.Marshal(&pb)
	if err != nil {
		t.Fatalf("Marshal v1: %v", err)
	}
	var v1Ckpt bytes.Buffer
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(v1Meta)))
	v1Ckpt.Write(lenBuf[:])
	v1Ckpt.Write(v1Meta)
	v1Ckpt.Write(raw[8+metaLen:])

	restored := newSaveTestMemoryFile(t, "", false)
	if err := restored.LoadFrom(context.Background(), &v1Ckpt, &LoadOpts{PageStorage: PageStorageInline}); err != nil {
		t.Fatalf("LoadFrom v1: %v", err)
	}
	t.Cleanup(func() {
		restored.RemoveFileMapping(noopFileMappingSpace{}, memmap.Uint64Range{0, fr.Length()}, fr.Start)
	})

	page1FR := memmap.FileRange{fr.Start + uint64(hostarch.PageSize), fr.Start + 2*uint64(hostarch.PageSize)}
	st, seq, err := restored.MapInternal(page1FR, fr, hostarch.ReadWrite)
	if err != nil {
		t.Fatalf("MapInternal v1: %v", err)
	}
	if got := seq.DropFirst64(page1FR.Start - st).Head().ToSlice()[17]; got != 77 {
		t.Errorf("v1 restored byte: got %d, want 77", got)
	}
}

func TestOverlayRejectsMemoryAccountingCommitted(t *testing.T) {
	dir := t.TempDir()
	var layerPaths []string
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, layer int) (*os.File, error) {
		p := fmt.Sprintf("%s/layer.%d", dir, layer)
		file, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		layerPaths = append(layerPaths, p)
		return file, nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingCommitted,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)

	fr := allocateSaveTestPages(t, f)
	pwritePage(t, f, fr, 1, 55)

	var meta bytes.Buffer
	if err := f.SaveTo(context.Background(), &meta, &SaveOpts{
		PageStorage:     PageStorageManual,
		ZeroPagesScan:   ZeroPagesScanNone,
		ExitAfterSaving: true,
	}); err != nil {
		t.Fatalf("SaveTo: %v", err)
	}
	ids := f.SavedLayers()
	if len(ids) != 1 {
		t.Fatalf("SavedLayers = %v, want 1 layer", ids)
	}

	// Pushing a new upper layer must be rejected under MemoryAccountingCommitted.
	if err := f.PushUpperLayer(ids[0]); err == nil {
		t.Fatal("PushUpperLayer succeeded with MemoryAccountingCommitted, want error")
	}

	// Restoring with non-empty lowers (ReuseUpper=false) must be rejected under
	// MemoryAccountingCommitted.
	rReject, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
		return openSaveTestFile(t, ""), nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingCommitted,
		Restore:          true,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile(Restore): %v", err)
	}
	t.Cleanup(rReject.Destroy)
	l0RO, err := os.Open(layerPaths[0])
	if err != nil {
		t.Fatalf("Open layer 0: %v", err)
	}
	if err := rReject.LoadFrom(context.Background(), bytes.NewReader(meta.Bytes()), &LoadOpts{
		PageStorage: PageStorageManual,
		ReuseUpper:  false,
		Layers:      []LoadLayer{{IDs: ids, File: l0RO}},
	}); err == nil {
		t.Fatal("LoadFrom with non-empty lowers succeeded with MemoryAccountingCommitted, want error")
	}

	// Restoring with ReuseUpper=true and empty lowers must still succeed under
	// MemoryAccountingCommitted.
	rReuse, err := NewMemoryFile(nil, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingCommitted,
		Restore:          true,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile(Restore, ReuseUpper): %v", err)
	}
	t.Cleanup(rReuse.Destroy)
	l0RW, err := os.OpenFile(layerPaths[0], os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("OpenFile layer 0: %v", err)
	}
	if err := rReuse.LoadFrom(context.Background(), bytes.NewReader(meta.Bytes()), &LoadOpts{
		PageStorage: PageStorageManual,
		ReuseUpper:  true,
		Layers:      []LoadLayer{{IDs: ids, File: l0RW}},
	}); err != nil {
		t.Fatalf("LoadFrom(ReuseUpper=true) with MemoryAccountingCommitted: %v", err)
	}
	t.Cleanup(func() {
		rReuse.RemoveFileMapping(noopFileMappingSpace{}, memmap.Uint64Range{0, fr.Length()}, fr.Start)
	})
	page1FR := memmap.FileRange{fr.Start + uint64(hostarch.PageSize), fr.Start + 2*uint64(hostarch.PageSize)}
	st, seq, err := rReuse.MapInternal(page1FR, fr, hostarch.ReadWrite)
	if err != nil {
		t.Fatalf("MapInternal after ReuseUpper restore: %v", err)
	}
	if got := seq.DropFirst64(page1FR.Start - st).Head().ToSlice()[17]; got != 55 {
		t.Errorf("restored byte: got %d, want 55", got)
	}
}

func TestOverlayCopyUpUnknownCommitmentAndAllocatedAccounting(t *testing.T) {
	usage.Init()
	dir := t.TempDir()
	var layerPaths []string
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, layer int) (*os.File, error) {
		p := fmt.Sprintf("%s/layer.%d", dir, layer)
		file, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		layerPaths = append(layerPaths, p)
		return file, nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingAllocated,
		CopyUpAlignShift: hostarch.PageShift,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)

	const cgID = 777
	beforeCG := usage.MemoryAccounting.TotalPerCg(cgID)

	pageSize := uint64(hostarch.PageSize)
	mr := memmap.Uint64Range{0, 4 * pageSize}
	fms := newTrackingFileMappingSpace()
	fr, err := f.Allocate(fms, mr, hostarch.ReadWrite, AllocOpts{
		Kind:    usage.Anonymous,
		MemCgID: cgID,
		Mode:    AllocateUncommitted,
	})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	removed := false
	t.Cleanup(func() {
		if !removed {
			f.RemoveFileMapping(fms, mr, fr.Start)
		}
	})
	if got, want := usage.MemoryAccounting.TotalPerCg(cgID), beforeCG+fr.Length(); got != want {
		t.Fatalf("after Allocate: cgroup usage = %d, want %d", got, want)
	}

	// Write page 1 without running any commitment scan, so its memAcct segment
	// remains unknown-commitment (knownCommitted == false).
	pwritePage(t, f, fr, 1, 88)

	// Save with PageStorageManual + ZeroPagesScanNone and push a new upper
	// layer; page 1 stays knownCommitted == false.
	var meta bytes.Buffer
	if err := f.SaveTo(context.Background(), &meta, &SaveOpts{
		PageStorage:   PageStorageManual,
		ZeroPagesScan: ZeroPagesScanNone,
	}); err != nil {
		t.Fatalf("SaveTo: %v", err)
	}
	ids := f.SavedLayers()
	if err := f.PushUpperLayer(ids[len(ids)-1]); err != nil {
		t.Fatalf("PushUpperLayer: %v", err)
	}
	if got, want := usage.MemoryAccounting.TotalPerCg(cgID), beforeCG+fr.Length(); got != want {
		t.Fatalf("after PushUpperLayer: cgroup usage = %d, want %d", got, want)
	}

	// Copying up page 1 must copy its non-zero contents even though
	// knownCommitted is false.
	page1FR := memmap.FileRange{fr.Start + pageSize, fr.Start + 2*pageSize}
	if err := f.MakeFileMappingsWritable(page1FR, fr); err != nil {
		t.Fatalf("MakeFileMappingsWritable: %v", err)
	}
	st, seq, err := f.MapInternal(page1FR, page1FR, hostarch.ReadWrite)
	if err != nil {
		t.Fatalf("MapInternal after copy-up: %v", err)
	}
	if got := seq.DropFirst64(page1FR.Start - st).Head().ToSlice()[17]; got != 88 {
		t.Fatalf("copied-up unknown-commitment page byte = %d, want 88", got)
	}
	if got, want := usage.MemoryAccounting.TotalPerCg(cgID), beforeCG+fr.Length(); got != want {
		t.Fatalf("after copy-up: cgroup usage = %d, want %d", got, want)
	}

	// Release all pages and wait for releaser to drain waste; cgroup usage must
	// return to baseline.
	f.RemoveFileMapping(fms, mr, fr.Start)
	removed = true
	f.mu.Lock()
	for f.haveWaste {
		f.mu.Unlock()
		runtime.Gosched()
		f.mu.Lock()
	}
	f.mu.Unlock()
	if got := usage.MemoryAccounting.TotalPerCg(cgID); got != beforeCG {
		t.Fatalf("after release: cgroup usage = %d, want %d", got, beforeCG)
	}

	// Restore with ReuseUpper=false and verify Allocated accounting restores
	// full cgroup usage for lower-layer pages.
	restored, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
		return openSaveTestFile(t, ""), nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingAllocated,
		Restore:          true,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile(Restore): %v", err)
	}
	t.Cleanup(restored.Destroy)
	l0RO, err := os.Open(layerPaths[0])
	if err != nil {
		t.Fatalf("Open layer 0: %v", err)
	}
	if err := restored.LoadFrom(context.Background(), bytes.NewReader(meta.Bytes()), &LoadOpts{
		PageStorage: PageStorageManual,
		ReuseUpper:  false,
		Layers:      []LoadLayer{{IDs: ids, File: l0RO}},
	}); err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if got, want := usage.MemoryAccounting.TotalPerCg(cgID), beforeCG+fr.Length(); got != want {
		t.Fatalf("after LoadFrom: cgroup usage = %d, want %d", got, want)
	}
	restored.RemoveFileMapping(noopFileMappingSpace{}, mr, fr.Start)
	restored.mu.Lock()
	for restored.haveWaste {
		restored.mu.Unlock()
		runtime.Gosched()
		restored.mu.Lock()
	}
	restored.mu.Unlock()
	if got := usage.MemoryAccounting.TotalPerCg(cgID); got != beforeCG {
		t.Fatalf("after restored release: cgroup usage = %d, want %d", got, beforeCG)
	}
}

type failingFileMappingSpace struct {
	failBegin bool
	beginMRs  []memmap.Uint64Range
	endMRs    []memmap.Uint64Range
}

func (s *failingFileMappingSpace) BeginFileMappingReadOnly(mr memmap.Uint64Range, _ memmap.File, _ memmap.FileRange) error {
	s.beginMRs = append(s.beginMRs, mr)
	if s.failBegin {
		return unix.ENOMEM
	}
	return nil
}

func (s *failingFileMappingSpace) EndFileMappingReadOnly(mr memmap.Uint64Range, _ memmap.File, _ memmap.FileRange) {
	s.endMRs = append(s.endMRs, mr)
}

func TestOverlayPushUpperLayerRollbackAndValidation(t *testing.T) {
	dir := t.TempDir()
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, layer int) (*os.File, error) {
		return os.CreateTemp(dir, fmt.Sprintf("layer-%d-", layer))
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingAllocated,
		CopyUpAlignShift: hostarch.PageShift,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)

	if err := f.PushUpperLayer(""); err == nil {
		t.Fatal("PushUpperLayer(\"\") succeeded, want error")
	}

	pageSize := uint64(hostarch.PageSize)
	mr0 := memmap.Uint64Range{0, pageSize}
	mr1 := memmap.Uint64Range{pageSize, 2 * pageSize}
	fmsA := &failingFileMappingSpace{}
	fmsB := &failingFileMappingSpace{failBegin: true}

	fr0, err := f.Allocate(fmsA, mr0, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate fr0: %v", err)
	}
	t.Cleanup(func() { f.RemoveFileMapping(fmsA, mr0, fr0.Start) })
	f.AddFileMapping(fmsB, mr0, fr0.Start, hostarch.ReadWrite, 0)
	t.Cleanup(func() { f.RemoveFileMapping(fmsB, mr0, fr0.Start) })

	// BeginFileMappingReadOnly fails on fmsB; fmsA must be rolled back via
	// EndFileMappingReadOnly and f must remain without lower layers.
	if err := f.PushUpperLayer("layer-0"); err == nil {
		t.Fatal("PushUpperLayer succeeded despite BeginFileMappingReadOnly error")
	}
	if len(fmsA.beginMRs) != 1 || len(fmsA.endMRs) != 1 {
		t.Fatalf("fmsA begin=%v end=%v, want 1 begin and 1 rollback end", fmsA.beginMRs, fmsA.endMRs)
	}
	if f.haveLowers {
		t.Fatal("f.haveLowers = true after failed PushUpperLayer, want false")
	}

	// Succeed pushing layer-0.
	fmsB.failBegin = false
	if err := f.PushUpperLayer("layer-0"); err != nil {
		t.Fatalf("PushUpperLayer(layer-0): %v", err)
	}
	if err := f.PushUpperLayer("layer-0"); err == nil {
		t.Fatal("duplicate PushUpperLayer(layer-0) succeeded, want error")
	}

	// Allocate a new upper-layer page fr1 while fr0 stays in layer-0.
	fmsLower := &failingFileMappingSpace{}
	f.AddFileMapping(fmsLower, mr0, fr0.Start, hostarch.Read, 0)
	t.Cleanup(func() { f.RemoveFileMapping(fmsLower, mr0, fr0.Start) })

	fmsUpperA := &failingFileMappingSpace{}
	fmsUpperB := &failingFileMappingSpace{failBegin: true}
	fr1, err := f.Allocate(fmsUpperA, mr1, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate fr1: %v", err)
	}
	t.Cleanup(func() { f.RemoveFileMapping(fmsUpperA, mr1, fr1.Start) })
	f.AddFileMapping(fmsUpperB, mr1, fr1.Start, hostarch.ReadWrite, 0)
	t.Cleanup(func() { f.RemoveFileMapping(fmsUpperB, mr1, fr1.Start) })

	if err := f.PushUpperLayer("layer-1"); err == nil {
		t.Fatal("PushUpperLayer(layer-1) succeeded despite fmsUpperB failure")
	}
	if len(fmsLower.beginMRs) != 0 || len(fmsLower.endMRs) != 0 {
		t.Fatalf("lower-layer mapping touched during failed PushUpperLayer: begin=%v end=%v", fmsLower.beginMRs, fmsLower.endMRs)
	}
	if len(fmsUpperA.beginMRs) != 1 || len(fmsUpperA.endMRs) != 1 {
		t.Fatalf("upper-layer mapping rollback failed: begin=%v end=%v", fmsUpperA.beginMRs, fmsUpperA.endMRs)
	}
	if _, _, err := f.MapInternal(fr1, fr1, hostarch.ReadWrite); err != nil {
		t.Fatalf("fr1 MapInternal(ReadWrite) failed after rollback: %v", err)
	}
}

func TestOverlayPushUpperLayersAtomic(t *testing.T) {
	dir := t.TempDir()
	newMF := func(prefix string) *MemoryFile {
		mf, err := NewMemoryFile(func(_ checkpoint.ResourceID, layer int) (*os.File, error) {
			return os.CreateTemp(dir, fmt.Sprintf("%s-%d-", prefix, layer))
		}, MemoryFileOpts{
			DelayedEviction:  DelayedEvictionDisabled,
			MemoryAccounting: MemoryAccountingAllocated,
			CopyUpAlignShift: hostarch.PageShift,
		})
		if err != nil {
			t.Fatalf("NewMemoryFile(%s): %v", prefix, err)
		}
		t.Cleanup(mf.Destroy)
		return mf
	}

	mf1 := newMF("mf1")
	mf2 := newMF("mf2")
	pageSize := uint64(hostarch.PageSize)
	mr := memmap.Uint64Range{0, pageSize}
	fms1 := &failingFileMappingSpace{}
	fr1, err := mf1.Allocate(fms1, mr, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("mf1.Allocate: %v", err)
	}
	t.Cleanup(func() { mf1.RemoveFileMapping(fms1, mr, fr1.Start) })

	fms2 := &failingFileMappingSpace{}
	fr2, err := mf2.Allocate(fms2, mr, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("mf2.Allocate: %v", err)
	}
	t.Cleanup(func() { mf2.RemoveFileMapping(fms2, mr, fr2.Start) })

	// Pin a page in mf2 so preparing mf2 fails after mf1 has been prepared.
	if err := mf2.PinPages(fr2, 0); err != nil {
		t.Fatalf("mf2.PinPages: %v", err)
	}
	t.Cleanup(func() { mf2.UnpinPages(fr2) })

	err = PushUpperLayers([]PushUpperLayerTarget{
		{MemoryFile: mf1, LowerLayerID: "mf1-layer-0"},
		{MemoryFile: mf2, LowerLayerID: "mf2-layer-0"},
	})
	if err == nil {
		t.Fatal("PushUpperLayers succeeded despite pinned page in mf2, want error")
	}
	if mf1.haveLowers || mf2.haveLowers {
		t.Fatalf("haveLowers after failed PushUpperLayers: mf1=%v mf2=%v, want false/false", mf1.haveLowers, mf2.haveLowers)
	}
	if len(fms1.beginMRs) != 1 || len(fms1.endMRs) != 1 {
		t.Fatalf("mf1 mapping not rolled back: begin=%v end=%v", fms1.beginMRs, fms1.endMRs)
	}
	if _, _, err := mf1.MapInternal(fr1, fr1, hostarch.ReadWrite); err != nil {
		t.Fatalf("mf1 MapInternal(ReadWrite) after rollback: %v", err)
	}
}

func TestOverlayMakeFileMappingsWritableRollbackAndScope(t *testing.T) {
	dir := t.TempDir()
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, layer int) (*os.File, error) {
		return os.CreateTemp(dir, fmt.Sprintf("layer-%d-", layer))
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingAllocated,
		// 2-page alignment so MakeFileMappingsWritable(page1, [page0,page1])
		// includes page0 in usedRanges while only page1 is in copyRanges.
		CopyUpAlignShift: hostarch.PageShift + 1,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)

	pageSize := uint64(hostarch.PageSize)
	mr := memmap.Uint64Range{0, 2 * pageSize}
	fmsInit := newTrackingFileMappingSpace()
	fr, err := f.Allocate(fmsInit, mr, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	t.Cleanup(func() { f.RemoveFileMapping(fmsInit, mr, fr.Start) })

	if err := f.PushUpperLayer("layer-0"); err != nil {
		t.Fatalf("PushUpperLayer: %v", err)
	}

	page0FR := memmap.FileRange{fr.Start, fr.Start + pageSize}
	page1FR := memmap.FileRange{fr.Start + pageSize, fr.Start + 2*pageSize}

	// Copy up page0 alone so page0 is in the upper layer and page1 is in layer-0.
	if err := f.MakeFileMappingsWritable(page0FR, page0FR); err != nil {
		t.Fatalf("MakeFileMappingsWritable(page0): %v", err)
	}

	fmsPage0 := &failingFileMappingSpace{}
	fmsPage1A := &failingFileMappingSpace{}
	fmsPage1B := &failingFileMappingSpace{failBegin: true}
	f.AddFileMapping(fmsPage0, memmap.Uint64Range{0, pageSize}, page0FR.Start, hostarch.ReadWrite, 0)
	t.Cleanup(func() { f.RemoveFileMapping(fmsPage0, memmap.Uint64Range{0, pageSize}, page0FR.Start) })
	f.AddFileMapping(fmsPage1A, memmap.Uint64Range{0, pageSize}, page1FR.Start, hostarch.ReadWrite, 0)
	t.Cleanup(func() { f.RemoveFileMapping(fmsPage1A, memmap.Uint64Range{0, pageSize}, page1FR.Start) })
	f.AddFileMapping(fmsPage1B, memmap.Uint64Range{0, pageSize}, page1FR.Start, hostarch.ReadWrite, 0)
	t.Cleanup(func() { f.RemoveFileMapping(fmsPage1B, memmap.Uint64Range{0, pageSize}, page1FR.Start) })

	if err := f.MakeFileMappingsWritable(page1FR, fr); err == nil {
		t.Fatal("MakeFileMappingsWritable(page1) succeeded despite fmsPage1B error")
	}
	if len(fmsPage0.beginMRs) != 0 || len(fmsPage0.endMRs) != 0 {
		t.Fatalf("already-upper page0 touched during copy-up of page1: begin=%v end=%v", fmsPage0.beginMRs, fmsPage0.endMRs)
	}
	if len(fmsPage1A.beginMRs) != 1 {
		t.Fatalf("fmsPage1A begin=%v, want 1", fmsPage1A.beginMRs)
	}
	if len(fmsPage1A.endMRs) != 0 {
		t.Fatalf("fmsPage1A end=%v, want 0 (lower-layer mapping must remain read-only)", fmsPage1A.endMRs)
	}
	if _, _, err := f.MapInternal(page1FR, page1FR, hostarch.ReadWrite); err != (memmap.CallMakeFileMappingsWritableError{}) {
		t.Fatalf("page1 MapInternal(ReadWrite): got %v, want CallMakeFileMappingsWritableError", err)
	}
}

func TestOverlayDataFDsMultiLayerBoundaries(t *testing.T) {
	dir := t.TempDir()
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, layer int) (*os.File, error) {
		return os.CreateTemp(dir, fmt.Sprintf("layer-%d-", layer))
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingAllocated,
		CopyUpAlignShift: hostarch.PageShift,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)

	pageSize := uint64(hostarch.PageSize)
	mr := memmap.Uint64Range{0, 4 * pageSize}
	fms := newTrackingFileMappingSpace()
	fr, err := f.Allocate(fms, mr, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	t.Cleanup(func() { f.RemoveFileMapping(fms, mr, fr.Start) })

	// Layer layout: [L0, L1, upper, L0].
	pwritePage(t, f, fr, 0, 10)
	pwritePage(t, f, fr, 1, 20)
	pwritePage(t, f, fr, 2, 30)
	pwritePage(t, f, fr, 3, 40)
	if err := f.PushUpperLayer("L0"); err != nil {
		t.Fatalf("PushUpperLayer(L0): %v", err)
	}
	p1FR := memmap.FileRange{fr.Start + pageSize, fr.Start + 2*pageSize}
	if err := f.MakeFileMappingsWritable(p1FR, p1FR); err != nil {
		t.Fatalf("MakeFileMappingsWritable(p1): %v", err)
	}
	pwritePage(t, f, fr, 1, 21)
	if err := f.PushUpperLayer("L1"); err != nil {
		t.Fatalf("PushUpperLayer(L1): %v", err)
	}
	p2FR := memmap.FileRange{fr.Start + 2*pageSize, fr.Start + 3*pageSize}
	if err := f.MakeFileMappingsWritable(p2FR, p2FR); err != nil {
		t.Fatalf("MakeFileMappingsWritable(p2): %v", err)
	}
	pwritePage(t, f, fr, 2, 32)

	l0FD := int(f.lowers[0].file.Fd())
	l1FD := int(f.lowers[1].file.Fd())
	upperFD := int(f.file.Fd())

	cases := []struct {
		name     string
		reqPages [2]uint64
		optPages [2]uint64
		at       hostarch.AccessType
		wantErr  error
		wantFDs  []int
	}{
		{
			name:     "read full 4 pages across 3 layers",
			reqPages: [2]uint64{0, 4},
			optPages: [2]uint64{0, 4},
			at:       hostarch.Read,
			wantFDs:  []int{l0FD, l1FD, upperFD, l0FD},
		},
		{
			name:     "read middle page trims different-FD optional neighbors",
			reqPages: [2]uint64{1, 2},
			optPages: [2]uint64{0, 4},
			at:       hostarch.Read,
			wantFDs:  []int{l1FD},
		},
		{
			name:     "write upper page with lower optional neighbors",
			reqPages: [2]uint64{2, 3},
			optPages: [2]uint64{0, 4},
			at:       hostarch.ReadWrite,
			wantFDs:  []int{upperFD},
		},
		{
			name:     "write lower page fails with CallMakeFileMappingsWritableError",
			reqPages: [2]uint64{1, 3},
			optPages: [2]uint64{0, 4},
			at:       hostarch.ReadWrite,
			wantErr:  memmap.CallMakeFileMappingsWritableError{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := memmap.FileRange{fr.Start + tc.reqPages[0]*pageSize, fr.Start + tc.reqPages[1]*pageSize}
			opt := memmap.FileRange{fr.Start + tc.optPages[0]*pageSize, fr.Start + tc.optPages[1]*pageSize}
			fdrs, err := f.DataFDs(req, opt, tc.at)
			if checkErr := memmap.CheckDataFDsResult(req, opt, fdrs, err); checkErr != nil {
				t.Fatalf("CheckDataFDsResult: %v", checkErr)
			}
			if err != tc.wantErr {
				t.Fatalf("DataFDs err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			var gotFDs []int
			for cur := fdrs; !cur.IsEmpty(); cur = cur.Tail() {
				gotFDs = append(gotFDs, cur.Head().FD)
			}
			if !slices.Equal(gotFDs, tc.wantFDs) {
				t.Fatalf("DataFDs FDs = %v, want %v", gotFDs, tc.wantFDs)
			}
		})
	}
}

func TestOverlayManualSaveThenInlineAndDenseSave(t *testing.T) {
	dir := t.TempDir()
	var layerPaths []string
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, layer int) (*os.File, error) {
		p := fmt.Sprintf("%s/layer.%d", dir, layer)
		file, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		layerPaths = append(layerPaths, p)
		return file, nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingAllocated,
		CopyUpAlignShift: hostarch.PageShift,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)

	pageSize := uint64(hostarch.PageSize)
	mr := memmap.Uint64Range{0, 2 * pageSize}
	fms := newTrackingFileMappingSpace()
	fr, err := f.Allocate(fms, mr, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	t.Cleanup(func() { f.RemoveFileMapping(fms, mr, fr.Start) })

	pwritePage(t, f, fr, 0, 51)
	pwritePage(t, f, fr, 1, 52)

	// First save with PageStorageManual + ZeroPagesScanNone and push upper layer.
	var manualMeta bytes.Buffer
	if err := f.SaveTo(context.Background(), &manualMeta, &SaveOpts{
		PageStorage:   PageStorageManual,
		ZeroPagesScan: ZeroPagesScanNone,
	}); err != nil {
		t.Fatalf("manual SaveTo: %v", err)
	}
	ids := f.SavedLayers()
	if err := f.PushUpperLayer(ids[len(ids)-1]); err != nil {
		t.Fatalf("PushUpperLayer: %v", err)
	}

	// Copy up and modify page 1 in the new upper layer; page 0 stays in lower layer 0.
	page1FR := memmap.FileRange{fr.Start + pageSize, fr.Start + 2*pageSize}
	if err := f.MakeFileMappingsWritable(page1FR, page1FR); err != nil {
		t.Fatalf("MakeFileMappingsWritable: %v", err)
	}
	pwritePage(t, f, fr, 1, 99)

	// Subsequent PageStorageInline save + restore must preserve both lower and upper pages.
	var inlineBuf bytes.Buffer
	if err := f.SaveTo(context.Background(), &inlineBuf, &SaveOpts{
		PageStorage: PageStorageInline,
	}); err != nil {
		t.Fatalf("inline SaveTo: %v", err)
	}
	restoredInline, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
		return openSaveTestFile(t, ""), nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingAllocated,
		Restore:          true,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile(inline restore): %v", err)
	}
	t.Cleanup(restoredInline.Destroy)
	l0Inline, err := os.Open(layerPaths[0])
	if err != nil {
		t.Fatalf("Open layer 0 for inline restore: %v", err)
	}
	if err := restoredInline.LoadFrom(context.Background(), bytes.NewReader(inlineBuf.Bytes()), &LoadOpts{
		PageStorage: PageStorageInline,
		Layers:      []LoadLayer{{IDs: ids, File: l0Inline}},
	}); err != nil {
		t.Fatalf("inline LoadFrom: %v", err)
	}
	t.Cleanup(func() { restoredInline.RemoveFileMapping(noopFileMappingSpace{}, mr, fr.Start) })
	verifyPages := func(name string, mf *MemoryFile) {
		t.Helper()
		for p, want := range []byte{51, 99} {
			pfr := memmap.FileRange{fr.Start + uint64(p)*pageSize, fr.Start + uint64(p+1)*pageSize}
			st, seq, err := mf.MapInternal(pfr, pfr, hostarch.Read)
			if err != nil {
				t.Fatalf("%s MapInternal(page %d): %v", name, p, err)
			}
			if got := seq.DropFirst64(pfr.Start - st).Head().ToSlice()[17]; got != want {
				t.Fatalf("%s page %d byte = %d, want %d", name, p, got, want)
			}
		}
	}
	verifyPages("inline", restoredInline)

	// Subsequent PageStorageDensePagesFile save + restore must also preserve both pages.
	var denseMeta bytes.Buffer
	var pages bytes.Buffer
	saveDone := make(chan error, 1)
	apfs, err := StartAsyncPagesFileSave(
		stateio.NewIOWriter(&pages, uint64(hostarch.PageSize), 1 /* maxRanges */, 2 /* maxParallel */),
		func(err error) { saveDone <- err },
	)
	if err != nil {
		t.Fatalf("StartAsyncPagesFileSave: %v", err)
	}
	saveErr := f.SaveTo(context.Background(), &denseMeta, &SaveOpts{
		PageStorage: PageStorageDensePagesFile,
		PagesFile:   apfs,
	})
	apfs.MemoryFilesDone()
	if asyncErr := <-saveDone; saveErr != nil || asyncErr != nil {
		t.Fatalf("dense SaveTo: saveErr=%v asyncErr=%v", saveErr, asyncErr)
	}
	restoredDense, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
		return openSaveTestFile(t, ""), nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingAllocated,
		Restore:          true,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile(dense restore): %v", err)
	}
	t.Cleanup(restoredDense.Destroy)
	loadDone := make(chan error, 1)
	apfl, err := StartAsyncPagesFileLoad(
		stateio.NewIOReader(bytes.NewReader(pages.Bytes()), uint64(hostarch.PageSize), 1 /* maxRanges */, 2 /* maxParallel */),
		func(err error) { loadDone <- err },
		nil,
		AsyncPagesFileLoadOpts{},
	)
	if err != nil {
		t.Fatalf("StartAsyncPagesFileLoad: %v", err)
	}
	l0Dense, err := os.Open(layerPaths[0])
	if err != nil {
		t.Fatalf("Open layer 0 for dense restore: %v", err)
	}
	loadErr := restoredDense.LoadFrom(context.Background(), bytes.NewReader(denseMeta.Bytes()), &LoadOpts{
		PageStorage: PageStorageDensePagesFile,
		PagesFile:   apfl,
		Layers:      []LoadLayer{{IDs: ids, File: l0Dense}},
	})
	apfl.MemoryFilesDone()
	if asyncErr := <-loadDone; loadErr != nil || asyncErr != nil {
		t.Fatalf("dense LoadFrom: loadErr=%v asyncErr=%v", loadErr, asyncErr)
	}
	t.Cleanup(func() { restoredDense.RemoveFileMapping(noopFileMappingSpace{}, mr, fr.Start) })
	verifyPages("dense", restoredDense)
}

func TestMemoryAccountingCommittedSkipsFileMappings(t *testing.T) {
	f, err := NewMemoryFile(func(_ checkpoint.ResourceID, _ int) (*os.File, error) {
		return openSaveTestFile(t, ""), nil
	}, MemoryFileOpts{
		DelayedEviction:  DelayedEvictionDisabled,
		MemoryAccounting: MemoryAccountingCommitted,
	})
	if err != nil {
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(f.Destroy)

	mr := memmap.Uint64Range{0, uint64(hostarch.PageSize)}
	fms := newTrackingFileMappingSpace()
	fr, err := f.Allocate(fms, mr, hostarch.ReadWrite, AllocOpts{Mode: AllocateUncommitted})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	t.Cleanup(func() { f.RemoveFileMapping(fms, mr, fr.Start) })
	f.AddFileMapping(fms, mr, fr.Start, hostarch.ReadWrite, 0)
	t.Cleanup(func() { f.RemoveFileMapping(fms, mr, fr.Start) })

	f.mu.Lock()
	empty := f.fileMappings.IsEmpty()
	f.mu.Unlock()
	if !empty {
		t.Fatal("fileMappings is non-empty under MemoryAccountingCommitted, want empty")
	}
}
