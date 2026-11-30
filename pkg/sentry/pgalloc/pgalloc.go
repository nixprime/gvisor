// Copyright 2018 The gVisor Authors.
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

// Package pgalloc contains the page allocator subsystem, which provides
// allocatable memory that may be mapped into application address spaces.
//
// Lock order:
//
//	MemoryFile.copyUpMu
//	  (memmap.FileMappingSpace locks, e.g. mm.MemoryManager.activeMu, MemoryFileAllocatedRange.mu)
//	    AsyncPagesFileLoad.amflsMu
//	      MemoryFile.mu
//	        AsyncPagesFileLoad.mu
package pgalloc

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/hostmm"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/sync"
)

// pagesPerHugePage returns the number of small pages in a huge page.
func pagesPerHugePage() uint64 {
	return uint64(hostarch.HugePageSize >> hostarch.PageShift)
}

// MemoryFile is a memmap.File whose pages may be allocated to arbitrary
// users.
type MemoryFile struct {
	memmap.DefaultMemoryType
	memmap.NoBufferedIOFallback

	// MemoryFile owns a single backing file. Each page in the backing file is
	// considered "committed" or "uncommitted". A page is committed if the host
	// kernel is spending resources to store its contents and uncommitted
	// otherwise. This definition includes pages that the host kernel has
	// swapped. This is intentional; it means that committed pages can only
	// become uncommitted as a result of MemoryFile's actions, such that page
	// commitment does not change even if host kernel swapping behavior changes.
	//
	// Each page in the MemoryFile is in one of the following logical states,
	// protected by mu:
	//
	// - Void: Pages beyond the backing file's current size cannot store data.
	// Void pages are uncommitted. Extending the file's size transitions pages
	// between the old and new sizes from void to free.
	//
	// - Free: Free pages are immediately allocatable. Free pages are
	// uncommitted, and implicitly zeroed. Free pages become used when they are
	// allocated.
	//
	// - Used: Used pages have been allocated and currently have a non-zero
	// reference count. Used pages may transition from uncommitted to committed
	// outside of MemoryFile's control, but can only transition from committed
	// to uncommitted via MemoryFile.Decommit(). The content of used pages is
	// unknown. Used pages become waste when their reference count becomes
	// zero.
	//
	// - Waste: Waste pages have no users, but cannot be immediately
	// reallocated since their commitment state and content is unknown. Waste
	// pages may be uncommitted or committed, but cannot transition between the
	// two. MemoryFile's releaser goroutine transitions pages from waste to
	// releasing. Allocations that may return committed pages can transition
	// pages from waste to used (referred to as "recycling").
	//
	// - Releasing: Releasing pages are waste pages that the releaser goroutine
	// has removed from waste-tracking, making them ineligible for recycling.
	// The releaser decommits releasing pages without holding mu, then
	// transitions them back to free or sub-released with mu locked.
	//
	// - Sub-release: Sub-released pages are released small pages within a
	// huge-page-backed allocation where the containing huge page as a whole
	// has not yet been released, which can arise because references are still
	// counted at page granularity within huge-page-backed ranges. Sub-released
	// pages cannot be used for allocations until release of the whole
	// containing huge page causes it to transition it to free. We assume that
	// sub-released pages are uncommitted; this isn't necessarily true (see
	// discussion of khugepaged elsewhere in this file), but the assumption is
	// consistent with legacy behavior.

	copyUpMu copyUpMutex
	mu       memoryFileMutex

	// fileMappings tracks active memmap.FileMappingSpace mappings by FileRange.
	// It is not populated when opts.MemoryAccounting == MemoryAccountingCommitted,
	// since lowers is always empty in that mode.
	//
	// fileMappings is protected by mu.
	fileMappings fileMappingSet

	// pagePins is the number of outstanding page pins. pagePins is protected by
	// mu.
	pagePins uint64

	// metadataLoaded is true once initial creation (for non-Restore
	// MemoryFiles) or LoadFrom metadata import has completed.
	// metadataLoaded is protected by mu.
	metadataLoaded bool

	// unwasteSmall and unwasteHuge track waste ranges backed by small/huge pages
	// respectively. Both sets are "inverted"; segments exist for all ranges that
	// are *not* waste, allowing use of segment.Set gap-tracking to efficiently
	// find ranges for both release and recycling allocations.
	//
	// unwasteSmall and unwasteHuge are protected by mu.
	unwasteSmall unwasteSet
	unwasteHuge  unwasteSet

	// haveWaste is true if there may be at least one waste page in the
	// MemoryFile.
	//
	// haveWaste is protected by mu.
	haveWaste bool

	// releaseCond is signaled (with mu locked) when haveWaste or destroyed
	// transitions from false to true.
	releaseCond sync.Cond

	// unfreeSmall and unfreeHuge track information for non-free ranges backed
	// by small/huge pages respectively. Each unfreeSet also contains segments
	// representing chunks that are backed by a different page size. Gaps in
	// the sets therefore represent free ranges backed by small/huge pages,
	// allowing use of segment.Set gap-tracking to efficiently find free ranges
	// for allocation.
	//
	// unfreeSmall and unfreeHuge are protected by mu.
	unfreeSmall unfreeSet
	unfreeHuge  unfreeSet

	// subreleased maps hugepage-aligned file offsets to the number of
	// sub-released small pages within the hugepage beginning at that offset.
	// subreleased is protected by mu.
	subreleased map[uint64]uint64

	// These fields are used for memory accounting.
	//
	// Under MemoryAccountingCommitted, memory accounting is based on
	// identifying the set of committed pages. Since we do not have direct
	// access to application page tables (on most platforms), tracking
	// application accesses to uncommitted pages to detect commitment would
	// introduce additional page faults, which would be prohibitively
	// expensive. Instead, we query the host kernel to determine which pages
	// are committed. Pages are accounted in usage.MemoryAccounting under their
	// allocation's memory kind if they are known-committed, and not accounted
	// otherwise.
	//
	// Under MemoryAccountingAllocated, all used pages are accounted at
	// allocation time; memAcct is still needed to track kind and memory
	// cgroup.
	//
	// In all memory accounting modes, these fields are also used by
	// f.SaveTo(), which temporarily requires committed pages to have at least
	// one non-zero byte, then saves only the set of committed pages.
	//
	// memAcct tracks memory accounting state, including commitment status, for
	// each page. Non-empty gaps in memAcct represent pages known to be
	// uncommitted (void, free, and sub-released pages).
	//
	// knownCommittedBytes is the number of bytes in the upper layer file known
	// to be committed, i.e. the span of all segments in memAcct for which
	// knownCommitted is true. Lower-layer pages always have knownCommitted set
	// to false.
	//
	// commitSeq is a sequence counter used to detect races between scans for
	// committed pages and concurrent decommitment.
	//
	// nextCommitScan is the next time at which UpdateUsage(nil) may scan the
	// backing file for commitment information.
	//
	// ongoingCommitScan is true while UpdateUsage(nil) is in progress. Writing
	// to it requires f.mu to be locked, but reading it does not.
	//
	// isSaving is true during f.SaveTo() to prevent concurrent calls to
	// f.UpdateUsage() from marking pages as committed.
	//
	// All of these fields are protected by mu.
	memAcct             memAcctSet
	knownCommittedBytes uint64
	commitSeq           uint64
	nextCommitScan      time.Time
	ongoingCommitScan   atomicbitops.Bool
	isSaving            bool

	// acctAllocatedBytes is the number of bytes in the file that are in the
	// used, waste, or releasing states. It is only maintained under
	// MemoryAccountingAllocated.
	acctAllocatedBytes atomicbitops.Uint64

	// evictable maps EvictableMemoryUsers to eviction state.
	//
	// evictable is protected by mu.
	evictable map[EvictableMemoryUser]*evictableMemoryUserInfo

	// evictionWG counts the number of goroutines currently performing evictions.
	evictionWG sync.WaitGroup

	// opts holds options passed to NewMemoryFile. opts is immutable.
	opts MemoryFileOpts

	copyUpSmallAlignShift uint8
	copyUpHugeAlignShift  uint8

	// newUpperLayerFile creates a new upper layer backing file.
	newUpperLayerFile func(resourceID checkpoint.ResourceID, layer int) (*os.File, error)

	// nextLayer is the layer index to pass to the next call to
	// newUpperLayerFile. nextLayer is protected by mu.
	nextLayer int

	// savable is true if this MemoryFile will be saved via SaveTo() during
	// the kernel's SaveTo operation.
	savable atomicbitops.Bool

	// destroyed is set by Destroy to instruct the releaser goroutine to
	// release all MemoryFile resources and exit. destroyed is protected by mu.
	destroyed bool

	// preserveUpperOnExit is set when SaveTo succeeds with PageStorageManual and
	// ExitAfterSaving, preventing upper-layer pages from being decommitted or
	// recycled while the sentry exits.
	preserveUpperOnExit atomic.Bool

	// stopNotifyPressure stops memory cgroup pressure level
	// notifications used to drive eviction. stopNotifyPressure is
	// immutable.
	stopNotifyPressure func()

	// If asyncPageLoad is non-nil, it tracks the state of in-progress or
	// failed async page loading.
	asyncPageLoad atomic.Pointer[asyncMemoryFileLoad]

	// file is the backing file for the upper layer.
	file *os.File

	lowers []lowerLayer

	// lastSavedLayers holds the layer IDs most recently written by SaveTo or
	// imported by LoadFrom. Protected by mu.
	lastSavedLayers []string

	// haveLowers is true if len(lowers) is non-zero. haveLowers is only mutable
	// during PushUpperLayer and LoadFrom.
	//
	// Invariant: haveLowers => opts.MemoryAccounting != MemoryAccountingCommitted.
	haveLowers bool

	// chunks holds metadata for each usable chunk in the backing file.
	//
	// chunks is at the end of MemoryFile in hopes of placing it on a relatively
	// quiet cache line, since MapInternal() is by far the hottest path through
	// pgalloc.
	//
	// chunks is protected by mu. chunks slices are immutable.
	chunks atomic.Pointer[[]chunkInfo]
}

const (
	chunkShift = 30
	chunkSize  = 1 << chunkShift // 1 GB
	chunkMask  = chunkSize - 1
	maxChunks  = math.MaxInt64 / chunkSize // because file size is int64
)

// lowerLayer represents a layer backed by a single file whose contents are
// immutable.
type lowerLayer struct {
	// ids are the layer IDs for the layers backed by this file.
	ids []string

	// file is the backing file.
	file *os.File
}

// chunkInfo is the value type of MemoryFile.chunks.
//
// +stateify savable
type chunkInfo struct {
	// mapping is the start address of a mapping of the chunk in the upper
	// layer.
	//
	// mapping is immutable.
	mapping uintptr `state:"nosave"`

	// lowerMappings holds the start address of a mapping of the chunk in each
	// lower layer, indexed by MemoryFile.lowers index, or 0 if the lower layer
	// does not span this chunk.
	//
	// lowerMappings is immutable.
	lowerMappings []uintptr `state:"nosave"`

	// huge is true if this chunk is expected to be hugepage-backed and false if
	// this chunk is expected to be smallpage-backed.
	//
	// huge is immutable.
	huge bool
}

func (f *MemoryFile) chunksLoad() []chunkInfo {
	return *f.chunks.Load()
}

// forEachChunk invokes fn on a sequence of chunks that collectively span all
// bytes in fr. In each call, chunkFR is the subset of fr that falls within
// chunk. If any call to f returns false, forEachChunk stops iteration and
// returns.
func (f *MemoryFile) forEachChunk(fr memmap.FileRange, fn func(chunk *chunkInfo, chunkFR memmap.FileRange) bool) {
	chunks := f.chunksLoad()
	chunkStart := fr.Start &^ chunkMask
	i := int(fr.Start / chunkSize)
	for chunkStart < fr.End {
		chunkEnd := chunkStart + chunkSize
		if !fn(&chunks[i], fr.Intersect(memmap.FileRange{chunkStart, chunkEnd})) {
			return
		}
		chunkStart = chunkEnd
		i++
	}
}

// unwasteInfo is the value type of MemoryFile.unwasteSmall/Huge.
//
// +stateify savable
type unwasteInfo struct{}

// unfreeInfo is the value type of MemoryFile.unfreeSmall/Huge.
//
// +stateify savable
type unfreeInfo struct {
	// refs is the per-page reference count. refs is non-zero for used pages,
	// and zero for void, waste, releasing, and sub-released pages, as well as
	// pages backed by a different page size.
	refs uint64

	// If lower >= 0, it is the index into MemoryFile.lowers of the lower layer
	// that contains data for these pages.
	lower int
}

// memAcctInfo is the value type of MemoryFile.memAcct.
//
// +stateify savable
type memAcctInfo struct {
	// kind is the memory accounting type. kind is allocation-dependent for
	// used pages, and usage.System for void, waste, releasing, and
	// sub-released pages.
	kind usage.MemoryKind

	// memCgID is the memory cgroup ID to which represented pages are accounted.
	memCgID uint32

	// knownCommitted is true if represented pages are definitely committed in
	// the upper layer file. (If knownCommitted is false, represented pages may
	// or may not be committed; pages that are definitely not committed are
	// represented by gaps in MemoryFile.memAcct. Lower-layer pages always have
	// knownCommitted == false.)
	knownCommitted bool

	// If true, represented pages are waste or releasing pages.
	wasteOrReleasing bool

	// If knownCommitted is false, commitSeq was the value of
	// MemoryFile.commitSeq when knownCommitted last transitioned to false.
	// Otherwise, commitSeq is 0.
	commitSeq uint64
}

// An EvictableMemoryUser represents a user of MemoryFile-allocated memory that
// may be asked to deallocate that memory in the presence of memory pressure.
type EvictableMemoryUser interface {
	// Evict requests that the EvictableMemoryUser deallocate memory used by
	// er, which was registered as evictable by a previous call to
	// MemoryFile.MarkEvictable.
	//
	// Evict is not required to deallocate memory. In particular, since pgalloc
	// must call Evict without holding locks to avoid circular lock ordering,
	// it is possible that the passed range has already been marked as
	// unevictable by a racing call to MemoryFile.MarkUnevictable.
	// Implementations of EvictableMemoryUser must detect such races and handle
	// them by making Evict have no effect on unevictable ranges.
	//
	// After a call to Evict, the MemoryFile will consider the evicted range
	// unevictable (i.e. it will not call Evict on the same range again) until
	// informed otherwise by a subsequent call to MarkEvictable.
	Evict(ctx context.Context, er EvictableRange)
}

// An EvictableRange represents a range of uint64 offsets in an
// EvictableMemoryUser.
//
// In practice, most EvictableMemoryUsers will probably be implementations of
// memmap.Mappable, and EvictableRange therefore corresponds to
// memmap.MappableRange. However, this package cannot depend on the memmap
// package, since doing so would create a circular dependency.
//
// type EvictableRange <generated using go_generics>

// evictableMemoryUserInfo is the value type of MemoryFile.evictable.
type evictableMemoryUserInfo struct {
	// ranges tracks all evictable ranges for the given user.
	ranges evictableRangeSet

	// If evicting is true, there is a goroutine currently evicting all
	// evictable ranges for this user.
	evicting bool
}

// MemoryFileOpts provides options to NewMemoryFile.
type MemoryFileOpts struct {
	// DelayedEviction controls the extent to which the MemoryFile may delay
	// eviction of evictable allocations.
	DelayedEviction DelayedEvictionType

	// If UseHostMemcgPressure is true, use host memory cgroup pressure level
	// notifications to determine when eviction is necessary. This option has
	// no effect unless DelayedEviction is DelayedEvictionEnabled.
	UseHostMemcgPressure bool

	// DecommitOnDestroy indicates whether the entire host file should be
	// decommitted on destruction. This is appropriate for host filesystem based
	// files that need to be explicitly cleaned up to release disk space.
	DecommitOnDestroy bool

	// If DisableIMAWorkAround is true, NewMemoryFile will not call
	// hostmm.IMAWorkAroundForMemFile().
	DisableIMAWorkAround bool

	// DiskBackedFile indicates that the MemoryFile is backed by a file on disk.
	DiskBackedFile bool

	// ResourceID is used to reassociate the MemoryFile with its replacement
	// during restore.
	ResourceID checkpoint.ResourceID

	// If ExpectHugepages is true, MemoryFile will expect that the host will
	// attempt to back AllocOpts.Huge == true allocations with huge pages. If
	// ExpectHugepages is false, MemoryFile will expect that the host will back
	// all allocations with small pages.
	ExpectHugepages bool

	// If AdviseHugepage is true, MemoryFile will request that the host back
	// AllocOpts.Huge == true allocations with huge pages using MADV_HUGEPAGE.
	AdviseHugepage bool

	// If AdviseNoHugepage is true, MemoryFile will request that the host back
	// AllocOpts.Huge == false allocations with small pages using
	// MADV_NOHUGEPAGE.
	AdviseNoHugepage bool

	// MemoryAccounting specifies how memory usage for pages allocated from
	// the MemoryFile is accounted in usage.MemoryAccounting.
	MemoryAccounting MemoryAccountingMode

	// CopyUpAlignShift is the binary logarithm of the copy-up size for write
	// requests on pages stored in lower layers.
	CopyUpAlignShift uint

	// If Restore is true, the MemoryFile will be initialized by a subsequent
	// call to LoadFrom, so NewMemoryFile will not open an initial upper layer
	// file.
	Restore bool

	// If DisableSeekData is true, MemoryFile.SaveTo will not use
	// lseek(SEEK_DATA/SEEK_HOLE) to skip host holes, and will instead scan all
	// possibly-committed pages directly.
	DisableSeekData bool
}

// MemoryAccountingMode is the type of MemoryFileOpts.MemoryAccounting.
type MemoryAccountingMode uint8

// MemoryAccountingMode values.
const (
	// MemoryAccountingCommitted accounts a page when it is committed, i.e.
	// when the host kernel begins spending resources to store its contents.
	//
	// MemoryAccountingCommitted is the zero value.
	MemoryAccountingCommitted MemoryAccountingMode = iota

	// MemoryAccountingAllocated accounts a page when it is allocated from the
	// MemoryFile.
	MemoryAccountingAllocated

	// MemoryAccountingDisabled does not report memory usage for the
	// MemoryFile in usage.MemoryAccounting.
	MemoryAccountingDisabled
)

// isAccounted reports whether an allocated page with the given commitment
// state is accounted in usage.MemoryAccounting, per m.
func (m MemoryAccountingMode) isAccounted(knownCommitted bool) bool {
	switch m {
	case MemoryAccountingAllocated:
		// Allocated pages are always accounted.
		return true
	case MemoryAccountingCommitted:
		return knownCommitted
	case MemoryAccountingDisabled:
		return false
	}
	panic(fmt.Sprintf("invalid MemoryAccountingMode: %v", m))
}

// DelayedEvictionType is the type of MemoryFileOpts.DelayedEviction.
type DelayedEvictionType uint8

const (
	// DelayedEvictionDefault has unspecified behavior.
	DelayedEvictionDefault DelayedEvictionType = iota

	// DelayedEvictionDisabled requires that evictable allocations are evicted
	// as soon as possible.
	DelayedEvictionDisabled

	// DelayedEvictionEnabled requests that the MemoryFile delay eviction of
	// evictable allocations until doing so is considered necessary to avoid
	// performance degradation due to host memory pressure, or OOM kills.
	//
	// As of this writing, the behavior of DelayedEvictionEnabled depends on
	// whether or not MemoryFileOpts.UseHostMemcgPressure is enabled:
	//
	//	- If UseHostMemcgPressure is true, evictions are delayed until memory
	//	pressure is indicated.
	//
	//	- Otherwise, evictions are only delayed until the releaser goroutine is
	//	out of work (pages to release).
	DelayedEvictionEnabled

	// DelayedEvictionManual requires that evictable allocations are only
	// evicted when MemoryFile.StartEvictions() is called. This is extremely
	// dangerous outside of tests.
	DelayedEvictionManual
)

// NewMemoryFile creates a MemoryFile whose upper layer files are provided by
// newUpperLayerFile. If NewMemoryFile succeeds, ownership of files returned by
// newUpperLayerFile is transferred to the returned MemoryFile.
func NewMemoryFile(newUpperLayerFile func(resourceID checkpoint.ResourceID, layer int) (*os.File, error), opts MemoryFileOpts) (*MemoryFile, error) {
	switch opts.DelayedEviction {
	case DelayedEvictionDefault:
		opts.DelayedEviction = DelayedEvictionEnabled
	case DelayedEvictionDisabled, DelayedEvictionManual:
		opts.UseHostMemcgPressure = false
	case DelayedEvictionEnabled:
		// ok
	default:
		return nil, fmt.Errorf("invalid MemoryFileOpts.DelayedEviction: %v", opts.DelayedEviction)
	}
	switch opts.MemoryAccounting {
	case MemoryAccountingCommitted, MemoryAccountingAllocated, MemoryAccountingDisabled:
		// ok
	default:
		return nil, fmt.Errorf("invalid MemoryFileOpts.MemoryAccounting: %v", opts.MemoryAccounting)
	}
	if opts.CopyUpAlignShift >= uint(hostarch.AddrBits) {
		return nil, fmt.Errorf("invalid MemoryFileOpts.CopyUpAlignShift: %d", opts.CopyUpAlignShift)
	}
	if newUpperLayerFile == nil && !opts.Restore {
		return nil, fmt.Errorf("newUpperLayerFile must be provided")
	}

	var file *os.File
	nextLayer := 0
	if !opts.Restore {
		var err error
		file, err = newUpperLayerFile(opts.ResourceID, 0)
		if err != nil {
			return nil, err
		}
		// Truncate the file to 0 bytes first to ensure that it's empty.
		if err := file.Truncate(0); err != nil {
			_ = file.Close()
			return nil, err
		}
		nextLayer = 1
	}

	f := &MemoryFile{
		opts:              opts,
		newUpperLayerFile: newUpperLayerFile,
		nextLayer:         nextLayer,
		metadataLoaded:    !opts.Restore,
		file:              file,
	}
	f.initFields()

	if f.opts.DelayedEviction == DelayedEvictionEnabled && f.opts.UseHostMemcgPressure {
		stop, err := hostmm.NotifyCurrentMemcgPressureCallback(func() {
			f.mu.Lock()
			startedAny := f.startEvictionsLocked()
			f.mu.Unlock()
			if startedAny {
				log.Debugf("pgalloc.MemoryFile performing evictions due to memcg pressure")
			}
		}, "low")
		if err != nil {
			if file != nil {
				_ = file.Close()
			}
			return nil, fmt.Errorf("failed to configure memcg pressure level notifications: %v", err)
		}
		f.stopNotifyPressure = stop
	}

	go f.releaserMain() // S/R-SAFE: f.mu

	if file != nil && !opts.DisableIMAWorkAround {
		hostmm.IMAWorkAroundForMemFile(file.Fd())
	}
	return f, nil
}

func (f *MemoryFile) initFields() {
	f.copyUpSmallAlignShift = uint8(max(hostarch.PageShift, f.opts.CopyUpAlignShift))
	f.copyUpHugeAlignShift = uint8(max(hostarch.HugePageShift, f.opts.CopyUpAlignShift))
	// Initially, all pages are void.
	fullFR := memmap.FileRange{0, math.MaxUint64}
	f.unwasteSmall.InsertRange(fullFR, unwasteInfo{})
	f.unwasteHuge.InsertRange(fullFR, unwasteInfo{})
	f.releaseCond.L = &f.mu
	f.unfreeSmall.InsertRange(fullFR, unfreeInfo{lower: -1})
	f.unfreeHuge.InsertRange(fullFR, unfreeInfo{lower: -1})
	f.subreleased = make(map[uint64]uint64)
	f.evictable = make(map[EvictableMemoryUser]*evictableMemoryUserInfo)
	chunks := []chunkInfo(nil)
	f.chunks.Store(&chunks)
}

// Destroy releases all resources used by f.
//
// Preconditions: All pages allocated by f have been freed.
//
// Postconditions: None of f's methods may be called after Destroy.
func (f *MemoryFile) Destroy() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.destroyed = true
	f.releaseCond.Signal()
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) releaserDestroyLocked() {
	if !f.destroyed {
		panic("destroyed is no longer set")
	}

	if f.opts.DecommitOnDestroy && !f.preserveUpperOnExit.Load() && f.file != nil {
		if chunks := f.chunksLoad(); len(chunks) != 0 {
			if err := f.decommitFile(memmap.FileRange{0, uint64(len(chunks)) * chunkSize}); err != nil {
				panic(fmt.Sprintf("failed to decommit entire memory file during destruction: %v", err))
			}
		}
	}

	if f.file != nil {
		f.file.Close()
		// Ensure that any attempts to use f.file.Fd() fail instead of getting a fd
		// that has possibly been reassigned.
		f.file = nil
	}
	for i := range f.lowers {
		if f.lowers[i].file != nil {
			f.lowers[i].file.Close()
			f.lowers[i].file = nil
		}
	}
	chunks := f.chunksLoad()
	for i := range chunks {
		chunk := &chunks[i]
		if chunk.mapping != 0 {
			_, _, errno := unix.Syscall(unix.SYS_MUNMAP, chunk.mapping, chunkSize, 0)
			if errno != 0 {
				log.Warningf("Failed to unmap mapping %#x for MemoryFile chunk %d: %v", chunk.mapping, i, errno)
			}
			chunk.mapping = 0
		}
		for li, lm := range chunk.lowerMappings {
			if lm != 0 {
				_, _, errno := unix.Syscall(unix.SYS_MUNMAP, lm, chunkSize, 0)
				if errno != 0 {
					log.Warningf("Failed to unmap lower layer %d mapping %#x for MemoryFile chunk %d: %v", li, lm, i, errno)
				}
				chunk.lowerMappings[li] = 0
			}
		}
	}
}

// Options returns a copy of the MemoryFile's options.
func (f *MemoryFile) Options() MemoryFileOpts {
	return f.opts
}

// AllocOpts are options used in MemoryFile.Allocate.
type AllocOpts struct {
	// Kind is the allocation's memory accounting type.
	Kind usage.MemoryKind

	// MemCgID is the memory cgroup ID and the zero value indicates that
	// the memory will not be accounted to any cgroup.
	MemCgID uint32

	// Mode controls the commitment status of returned pages.
	Mode AllocationMode

	// If Huge is true, the allocation should be hugepage-backed if possible.
	Huge bool

	// Dir indicates the direction in which offsets are allocated.
	Dir Direction

	// If ReaderFunc is provided, the allocated memory is filled by calling it
	// repeatedly until either length bytes are read or a non-nil error is
	// returned. It returns the allocated memory, truncated down to the nearest
	// page. If this is shorter than length bytes due to an error returned by
	// ReaderFunc, it returns the partially filled fr and error.
	ReaderFunc safemem.ReaderFunc
}

// Direction is the type of AllocOpts.Dir.
type Direction uint8

const (
	// BottomUp allocates offsets in increasing offsets.
	BottomUp Direction = iota
	// TopDown allocates offsets in decreasing offsets.
	TopDown
)

// String implements fmt.Stringer.
func (d Direction) String() string {
	switch d {
	case BottomUp:
		return "up"
	case TopDown:
		return "down"
	}
	panic(fmt.Sprintf("invalid direction: %d", d))
}

// AllocationMode is the type of AllocOpts.Mode.
type AllocationMode int

const (
	// AllocateUncommitted indicates that MemoryFile.Allocate() must return
	// uncommitted pages if MemoryAccountingCommitted is in effect.
	AllocateUncommitted AllocationMode = iota

	// AllocateCallerIndirectCommit indicates that the caller of
	// MemoryFile.Allocate() intends to commit all allocated pages, without
	// using our page tables. Thus, Allocate() may return committed or
	// uncommitted pages.
	AllocateCallerIndirectCommit

	// AllocateAndCommit indicates that MemoryFile.Allocate() must return
	// committed pages.
	AllocateAndCommit

	// AllocateAndWritePopulate indicates that the caller of
	// MemoryFile.Allocate() intends to commit all allocated pages, using our
	// page tables. Thus, Allocate() may return committed or uncommitted pages,
	// and should pre-populate page table entries permitting writing for
	// mappings of those pages returned by MapInternal().
	AllocateAndWritePopulate
)

// allocState holds the state of a call to MemoryFile.Allocate().
type allocState struct {
	length     uint64
	opts       AllocOpts
	fms        memmap.FileMappingSpace
	mr         memmap.Uint64Range
	willCommit bool // either us or our caller
	recycled   bool
	huge       bool
}

// Allocate returns a range of initially-zeroed pages of length mr.Length(),
// with a single File mapping from mr in fms to the returned range with
// permissions at, in the sense of memmap.File.AddFileMapping. Ranges returned
// by Allocate are never read-only in the sense of
// memmap.FileMappingSpace.BeginFileMappingReadOnly. When the last mapping or
// pin on an allocated page is released, ownership of the page is returned to
// the MemoryFile, allowing it to be returned by a future call to Allocate.
//
// Preconditions:
//   - mr.Length() > 0.
//   - mr must be page-aligned.
//   - If opts.Huge == true, mr.Length() must be hugepage-aligned.
func (f *MemoryFile) Allocate(fms memmap.FileMappingSpace, mr memmap.Uint64Range, at hostarch.AccessType, opts AllocOpts) (memmap.FileRange, error) {
	length := mr.Length()
	if !mr.WellFormed() || length == 0 || !hostarch.IsPageAligned(mr.Start) || !hostarch.IsPageAligned(mr.End) || (opts.Huge && !hostarch.IsHugePageAligned(length)) {
		panic(fmt.Sprintf("invalid allocation range: %v", mr))
	}

	alloc := allocState{
		length:     length,
		opts:       opts,
		fms:        fms,
		mr:         mr,
		willCommit: opts.Mode != AllocateUncommitted,
		huge:       opts.Huge && f.opts.ExpectHugepages,
	}

	fr, err := f.findAllocatableAndMarkUsed(&alloc)
	if err != nil {
		return fr, err
	}

	var dsts safemem.BlockSeq
	needHugeTouch := false
	if alloc.recycled {
		// We will need writable page table entries in our address space to
		// zero these pages.
		alloc.opts.Mode = AllocateAndWritePopulate
	} else if (alloc.opts.Mode == AllocateCallerIndirectCommit || alloc.opts.Mode == AllocateAndCommit) && ((alloc.huge && f.opts.AdviseHugepage) || (!alloc.huge && f.opts.AdviseNoHugepage)) {
		// If Mode is AllocateCallerIndirectCommit and we do nothing, the
		// first access to the allocation may be by the application,
		// through a platform.AddressSpace, which may not have
		// MADV_HUGEPAGE (=> vma flag VM_HUGEPAGE) set. Consequently,
		// shmem_fault() => shmem_get_folio_gfp() will commit a small page.
		//
		// If Mode is AllocateAndCommit and we do nothing, the first access
		// to the allocation is via fallocate(2), which has the same
		// problem: shmem_fallocate() => shmem_get_folio() =>
		// shmem_get_folio_gfp(vma=NULL).
		//
		// khugepaged may eventually collapse the containing
		// hugepage-aligned region into a huge page when it scans our
		// mapping (khugepaged_scan_mm_slot() => khugepaged_scan_file()),
		// but this depends on khugepaged_max_ptes_none, and in addition to
		// the latency and overhead of doing so, this will incur another
		// round of page faults.
		//
		// If write-populating through our mappings succeeds, then it will
		// avoid this problem. Otherwise, we need to touch each huge page
		// through our mappings.
		//
		// An analogous problem applies if MADV_NOHUGEPAGE is required
		// rather than MADV_HUGEPAGE; MADV_NOHUGEPAGE is only enabled if
		// the file defaults to huge pages, so populating or touching
		// through our mappings is needed to ensure that the allocation is
		// small-page-backed. In this case, we only need to force
		// commitment of one small page per huge page to prevent future
		// page faults within the huge page from faulting a huge page,
		// though there's nothing we can do about khugepaged.
		alloc.opts.Mode = AllocateAndWritePopulate
		needHugeTouch = true
	}

	switch alloc.opts.Mode {
	case AllocateUncommitted, AllocateCallerIndirectCommit:
		// Nothing for us to do.
	case AllocateAndCommit:
		if err := f.commitFile(fr); err != nil {
			f.RemoveFileMapping(fms, mr, fr.Start)
			return memmap.FileRange{}, err
		}
	case AllocateAndWritePopulate:
		_, dsts, err = f.MapInternal(fr, fr, hostarch.Write)
		if err != nil {
			f.RemoveFileMapping(fms, mr, fr.Start)
			return memmap.FileRange{}, err
		}
		if canPopulate() {
			rem := dsts
			for tryPopulate(rem.Head()) {
				rem = rem.Tail()
				if rem.IsEmpty() {
					needHugeTouch = false
					break
				}
			}
		}
		if alloc.recycled {
			// The contents of recycled waste pages are initially unknown, so we
			// need to zero them. Zeroing also commits them unless it skips pages
			// of a disk-backed file; commit those if the caller asked for
			// AllocateAndCommit.
			if !f.manuallyZero(fr) && opts.Mode == AllocateAndCommit {
				if err := f.commitFile(fr); err != nil {
					f.RemoveFileMapping(fms, mr, fr.Start)
					return memmap.FileRange{}, err
				}
			}
		} else if needHugeTouch {
			// We only need to touch a single byte in each huge page.
			f.forEachMappingSlice(fr, func(bs []byte) {
				for i := 0; i < len(bs); i += int(hostarch.HugePageSize) {
					bs[i] = 0
				}
			})
		}
	default:
		panic(fmt.Sprintf("unknown AllocOpts.Mode %d", alloc.opts.Mode))
	}

	if alloc.opts.ReaderFunc != nil {
		if dsts.IsEmpty() {
			_, dsts, err = f.MapInternal(fr, fr, hostarch.Write)
			if err != nil {
				f.RemoveFileMapping(fms, mr, fr.Start)
				return memmap.FileRange{}, err
			}
		}
		n, err := safemem.ReadFullToBlocks(alloc.opts.ReaderFunc, dsts)
		un := uint64(hostarch.Addr(n).RoundDown())
		if un < length {
			// Free unused memory and update fr to contain only the memory that is
			// still allocated.
			f.RemoveFileMapping(fms, memmap.Uint64Range{mr.Start + un, mr.End}, fr.Start+un)
			fr.End = fr.Start + un
		}
		if err != nil {
			return fr, err
		}
	}

	return fr, nil
}

func (f *MemoryFile) findAllocatableAndMarkUsed(alloc *allocState) (fr memmap.FileRange, err error) {
	unwaste := &f.unwasteSmall
	unfree := &f.unfreeSmall
	if alloc.huge {
		unwaste = &f.unwasteHuge
		unfree = &f.unfreeHuge
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if alloc.willCommit || f.opts.MemoryAccounting != MemoryAccountingCommitted {
		// Try to recycle waste pages, since this avoids the overhead of
		// decommitting and then committing them again.
		var uwgap unwasteGapIterator
		uwgap, fr = findRecyclable(unwaste, alloc)
		if uwgap.Ok() {
			alloc.recycled = true
			unwaste.Insert(uwgap, fr, unwasteInfo{})
			// Update reference count for these pages from 0 to 1.
			unfree.MutateFullRange(fr, func(ufseg unfreeIterator) bool {
				uf := ufseg.ValuePtr()
				if uf.refs != 0 || uf.lower >= 0 {
					panic(fmt.Sprintf("waste pages %v have unexpected state %+v during recycling of %v\n%s", ufseg.Range(), *uf, fr, f.stringLocked()))
				}
				uf.refs = 1
				return true
			})
			if alloc.fms != nil {
				f.addFileMappingLocked(alloc.fms, alloc.mr, fr.Start)
			}
			// These pages should all be unknown-commitment or known-committed;
			// mark them unknown-commitment, for consistency with non-recycling
			// allocations (below).
			f.memAcct.MutateFullRange(fr, func(maseg memAcctIterator) bool {
				ma := maseg.ValuePtr()
				malen := maseg.Range().Length()
				wasCommitted := ma.knownCommitted
				if ma.kind != usage.System {
					panic(fmt.Sprintf("waste pages %v have unexpected kind %v\n%s", maseg.Range(), ma.kind, f.stringLocked()))
				}
				ma.knownCommitted = false
				ma.commitSeq = f.commitSeq
				if wasCommitted {
					f.knownCommittedBytes -= malen
				}
				if f.opts.MemoryAccounting.isAccounted(wasCommitted) {
					usage.MemoryAccounting.Dec(malen, usage.System, ma.memCgID)
				}
				ma.kind = alloc.opts.Kind
				ma.memCgID = alloc.opts.MemCgID
				ma.wasteOrReleasing = false
				if f.opts.MemoryAccounting == MemoryAccountingAllocated {
					usage.MemoryAccounting.Inc(malen, alloc.opts.Kind, alloc.opts.MemCgID)
				}
				return true
			})
			return
		}
	}

	// No suitable waste pages or we can't use them.
retryFree:
	// Try to allocate free pages from existing chunks.
	var ufgap unfreeGapIterator
	if alloc.opts.Dir == BottomUp {
		ufgap = unfree.FirstLargeEnoughGap(alloc.length)
	} else {
		ufgap = unfree.LastLargeEnoughGap(alloc.length)
	}
	if !ufgap.Ok() {
		// Extend the file to create more chunks.
		err = f.extendChunksLocked(alloc)
		if err != nil {
			return
		}
		// Retry the allocation using new chunks.
		goto retryFree
	}
	if alloc.opts.Dir == BottomUp {
		fr = memmap.FileRange{
			Start: ufgap.Start(),
			End:   ufgap.Start() + alloc.length,
		}
	} else {
		fr = memmap.FileRange{
			Start: ufgap.End() - alloc.length,
			End:   ufgap.End(),
		}
	}
	unfree.Insert(ufgap, fr, unfreeInfo{refs: 1, lower: -1})
	if alloc.fms != nil {
		f.addFileMappingLocked(alloc.fms, alloc.mr, fr.Start)
	}
	// These pages should all be known-decommitted; mark them
	// unknown-commitment, since they can be concurrently committed by the
	// allocation's users at any time until deallocation.
	//
	// If alloc.willCommit is true, we expect these pages to become committed
	// in the near future; mark them unknown-commitment anyway, since marking
	// them committed prematurely makes them more likely to be saved even if
	// zeroed, unless SaveOpts.ZeroPagesScan is ZeroPagesScanAll.
	f.memAcct.InsertRange(fr, memAcctInfo{
		kind:           alloc.opts.Kind,
		memCgID:        alloc.opts.MemCgID,
		knownCommitted: false,
		commitSeq:      f.commitSeq,
	})
	if f.opts.MemoryAccounting == MemoryAccountingAllocated {
		usage.MemoryAccounting.Inc(fr.Length(), alloc.opts.Kind, alloc.opts.MemCgID)
		f.acctAllocatedBytes.Add(fr.Length())
	}
	return
}

// findRecyclable returns a gap in unwaste that is large enough for alloc, and
// the range within it that alloc should recycle. Huge allocations must be
// hugepage-aligned to be backed by huge pages, but waste is only page-aligned,
// so if the first large enough gap can't fit an aligned range, a gap large
// enough to contain one is used instead.
func findRecyclable(unwaste *unwasteSet, alloc *allocState) (unwasteGapIterator, memmap.FileRange) {
	uwgap := largeEnoughGap(unwaste, alloc, alloc.length)
	if !uwgap.Ok() {
		return uwgap, memmap.FileRange{}
	}
	fr, ok := recycleRange(uwgap, alloc)
	if !ok && alloc.huge {
		// A gap this large always contains a hugepage-aligned range of
		// alloc.length bytes.
		minSize := alloc.length + uint64(hostarch.HugePageSize) - uint64(hostarch.PageSize)
		if minSize < alloc.length { // overflow
			return unwasteGapIterator{}, memmap.FileRange{}
		}
		if uwgap = largeEnoughGap(unwaste, alloc, minSize); !uwgap.Ok() {
			return uwgap, memmap.FileRange{}
		}
		fr, ok = recycleRange(uwgap, alloc)
	}
	if !ok {
		return unwasteGapIterator{}, memmap.FileRange{}
	}
	return uwgap, fr
}

func largeEnoughGap(unwaste *unwasteSet, alloc *allocState, minSize uint64) unwasteGapIterator {
	if alloc.opts.Dir == BottomUp {
		return unwaste.FirstLargeEnoughGap(minSize)
	}
	return unwaste.LastLargeEnoughGap(minSize)
}

// recycleRange returns the range in uwgap that alloc should recycle, and
// whether uwgap can fit it.
func recycleRange(uwgap unwasteGapIterator, alloc *allocState) (memmap.FileRange, bool) {
	var fr memmap.FileRange
	if alloc.opts.Dir == BottomUp {
		fr.Start = uwgap.Start()
		if alloc.huge {
			var ok bool
			if fr.Start, ok = hostarch.HugePageRoundUp(fr.Start); !ok {
				return fr, false
			}
		}
		fr.End = fr.Start + alloc.length
	} else {
		fr.End = uwgap.End()
		if alloc.huge {
			fr.End = hostarch.HugePageRoundDown(fr.End)
		}
		fr.Start = fr.End - alloc.length
	}
	return fr, uwgap.Range().IsSupersetOf(fr)
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) extendChunksLocked(alloc *allocState) error {
	unfree := &f.unfreeSmall
	if alloc.huge {
		unfree = &f.unfreeHuge
	}

	oldChunks := f.chunksLoad()
	oldNrChunks := uint64(len(oldChunks))
	oldFileSize := oldNrChunks * chunkSize

	// Determine how many chunks we need to satisfy alloc.
	tail := uint64(0)
	if oldNrChunks != 0 {
		if lastChunk := oldChunks[oldNrChunks-1]; lastChunk.huge == alloc.huge {
			// We can use free pages at the end of the current last chunk.
			if ufgap := unfree.FindGap(oldFileSize - 1); ufgap.Ok() {
				tail = ufgap.Range().Length()
			}
		}
	}
	incNrChunks := (alloc.length + chunkMask - tail) / chunkSize
	incFileSize := incNrChunks * chunkSize
	newNrChunks := oldNrChunks + incNrChunks
	if newNrChunks > maxChunks || newNrChunks < oldNrChunks /* overflow */ {
		return linuxerr.ENOMEM
	}
	newFileSize := newNrChunks * chunkSize

	// Extend the backing file and obtain mappings for the new chunks. If the
	// backing file is memory-backed, and THP is enabled, Linux will align our
	// mapping to a hugepage boundary; see
	// mm/shmem.c:shmem_get_unmapped_area().
	//
	// In tests, f.file may be nil.
	var mapStart uintptr
	if f.file != nil {
		if err := f.file.Truncate(int64(newFileSize)); err != nil {
			return err
		}
		m, _, errno := unix.Syscall6(
			unix.SYS_MMAP,
			0,
			uintptr(incFileSize),
			unix.PROT_READ|unix.PROT_WRITE,
			unix.MAP_SHARED,
			f.file.Fd(),
			uintptr(oldFileSize))
		if errno != 0 {
			return errno
		}
		mapStart = m
		f.madviseChunkMapping(mapStart, uintptr(incFileSize), alloc.huge)
	}

	// Update chunk state.
	newChunks := make([]chunkInfo, newNrChunks)
	copy(newChunks, oldChunks)
	m := mapStart
	for i := oldNrChunks; i < newNrChunks; i++ {
		newChunks[i].huge = alloc.huge
		if f.file != nil {
			newChunks[i].mapping = m
			m += chunkSize
		}
	}
	f.chunks.Store(&newChunks)

	// Mark void pages free.
	unfree.RemoveFullRange(memmap.FileRange{
		Start: oldNrChunks * chunkSize,
		End:   newNrChunks * chunkSize,
	})

	return nil
}

func (f *MemoryFile) madviseChunkMapping(addr, len uintptr, huge bool) {
	if huge {
		if f.opts.AdviseHugepage {
			_, _, errno := unix.Syscall(unix.SYS_MADVISE, addr, len, unix.MADV_HUGEPAGE)
			if errno != 0 {
				// Log this failure but continue.
				log.Warningf("PERF: madvise(%#x, %d, MADV_HUGEPAGE) failed: %s", addr, len, errno)
			}
		}
	} else {
		if f.opts.AdviseNoHugepage {
			_, _, errno := unix.Syscall(unix.SYS_MADVISE, addr, len, unix.MADV_NOHUGEPAGE)
			if errno != 0 {
				// Log this failure but continue.
				log.Warningf("madvise(%#x, %d, MADV_NOHUGEPAGE) failed: %s", addr, len, errno)
			}
		}
	}
}

var mlockDisabled atomicbitops.Uint32
var madvPopulateWriteDisabled atomicbitops.Uint32

func canPopulate() bool {
	return mlockDisabled.Load() == 0 || madvPopulateWriteDisabled.Load() == 0
}

func tryPopulateMadv(b safemem.Block) bool {
	if madvPopulateWriteDisabled.Load() != 0 {
		return false
	}
	// Only call madvise(MADV_POPULATE_WRITE) if >=2 pages are being populated.
	// 1 syscall overhead >= 1 page fault overhead. This is because syscalls are
	// susceptible to additional overheads like seccomp-bpf filters and auditing.
	if b.Len() <= int(hostarch.PageSize) {
		return true
	}
	_, _, errno := unix.Syscall(unix.SYS_MADVISE, b.Addr(), uintptr(b.Len()), unix.MADV_POPULATE_WRITE)
	if errno != 0 {
		if errno == unix.EINVAL {
			// EINVAL is expected if MADV_POPULATE_WRITE is not supported (Linux <5.14).
			log.Infof("PERF: Disabling pgalloc.MemoryFile.AllocateAndFill pre-population by MADV_POPULATE_WRITE: madvise failed: %s", errno)
		} else {
			log.Warningf("PERF: Disabling pgalloc.MemoryFile.AllocateAndFill pre-population by MADV_POPULATE_WRITE: madvise failed: %s", errno)
		}
		madvPopulateWriteDisabled.Store(1)
		return false
	}
	return true
}

func tryPopulateMlock(b safemem.Block) bool {
	if mlockDisabled.Load() != 0 {
		return false
	}
	// Call mlock to populate pages, then munlock to cancel the mlock (but keep
	// the pages populated). Only do so for hugepage-aligned address ranges to
	// ensure that splitting the VMA in mlock doesn't split any existing
	// hugepages. This assumes that two host syscalls, plus the MM overhead of
	// mlock + munlock, is faster on average than trapping for
	// HugePageSize/PageSize small page faults.
	start, ok := hostarch.Addr(b.Addr()).HugeRoundUp()
	if !ok {
		return true
	}
	end := hostarch.Addr(b.Addr() + uintptr(b.Len())).HugeRoundDown()
	if start >= end {
		return true
	}
	_, _, errno := unix.Syscall(unix.SYS_MLOCK, uintptr(start), uintptr(end-start), 0)
	unix.RawSyscall(unix.SYS_MUNLOCK, uintptr(start), uintptr(end-start), 0)
	if errno != 0 {
		if errno == unix.ENOMEM || errno == unix.EPERM {
			// These errors are expected from hitting non-zero RLIMIT_MEMLOCK, or
			// hitting zero RLIMIT_MEMLOCK without CAP_IPC_LOCK, respectively.
			log.Infof("PERF: Disabling pgalloc.MemoryFile.AllocateAndFill pre-population by mlock: mlock failed: %s", errno)
		} else {
			log.Warningf("PERF: Disabling pgalloc.MemoryFile.AllocateAndFill pre-population by mlock: mlock failed: %s", errno)
		}
		mlockDisabled.Store(1)
		return false
	}
	return true
}

func tryPopulate(b safemem.Block) bool {
	// There are two approaches for populating writable pages:
	// 1. madvise(MADV_POPULATE_WRITE). It has the desired effect: "Populate
	//    (prefault) page tables writable, faulting in all pages in the range
	//    just as if manually writing to each each page".
	// 2. Call mlock to populate pages, then munlock to cancel the mlock (but
	//    keep the pages populated).
	//
	// Prefer the madvise(MADV_POPULATE_WRITE) approach because:
	// - Only requires 1 syscall, as opposed to 2 syscalls with mlock approach.
	// - It is faster because it doesn't have to modify vmas like mlock does.
	// - It works for disk-backed memory mappings too. The mlock approach doesn't
	//   work for disk-backed filesystems (e.g. ext4). This is because
	//   mlock(2) => mm/gup.c:__mm_populate() emulates a read fault on writable
	//   MAP_SHARED mappings. For memory-backed (shmem) files,
	//   mm/mmap.c:vma_set_page_prot() => vma_wants_writenotify() is false, so
	//   the page table entries populated by a read fault are writable. For
	//   disk-backed files, vma_set_page_prot() => vma_wants_writenotify() is
	//   true, so the page table entries populated by a read fault are read-only.
	if tryPopulateMadv(b) {
		return true
	}
	return tryPopulateMlock(b)
}

// Decommit uncommits the given pages, causing them to become zeroed.
//
// Preconditions:
//   - fr.Start and fr.End must be page-aligned.
//   - fr.Length() > 0.
//   - At least one reference must be held on all pages in fr.
//   - All pages in fr must reside in the upper layer.
func (f *MemoryFile) Decommit(fr memmap.FileRange) {
	if !fr.WellFormed() || fr.Length() == 0 || !hostarch.IsPageAligned(fr.Start) || !hostarch.IsPageAligned(fr.End) {
		panic(fmt.Sprintf("invalid range: %v", fr))
	}
	if f.preserveUpperOnExit.Load() {
		return
	}

	f.decommitOrManuallyZero(fr)

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.haveLowers && f.rangeHasLowerLocked(fr) {
		panic(fmt.Sprintf("Decommit(%v) called on lower-layer pages", fr))
	}
	f.memAcct.MutateFullRange(fr, func(maseg memAcctIterator) bool {
		ma := maseg.ValuePtr()
		if ma.knownCommitted {
			ma.knownCommitted = false
			malen := maseg.Range().Length()
			f.knownCommittedBytes -= malen
			if f.opts.MemoryAccounting == MemoryAccountingCommitted {
				usage.MemoryAccounting.Dec(malen, ma.kind, ma.memCgID)
			}
		}
		// Update commitSeq to invalidate any observations made by
		// concurrent calls to f.updateUsageLocked().
		ma.commitSeq = f.commitSeq
		return true
	})
}

func (f *MemoryFile) commitFile(fr memmap.FileRange) error {
	// "The default operation (i.e., mode is zero) of fallocate() allocates the
	// disk space within the range specified by offset and len." - fallocate(2)
	return unix.Fallocate(
		int(f.file.Fd()),
		0, // mode
		int64(fr.Start),
		int64(fr.Length()))
}

func (f *MemoryFile) decommitFile(fr memmap.FileRange) error {
	// "After a successful call, subsequent reads from this range will
	// return zeroes. The FALLOC_FL_PUNCH_HOLE flag must be ORed with
	// FALLOC_FL_KEEP_SIZE in mode ..." - fallocate(2)
	return unix.Fallocate(
		int(f.file.Fd()),
		unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE,
		int64(fr.Start),
		int64(fr.Length()))
}

// manuallyZero zeroes the pages in fr through f's mappings. It returns false if
// it skipped pages of a disk-backed file; see zeroDiskBacked.
func (f *MemoryFile) manuallyZero(fr memmap.FileRange) bool {
	wroteAll := true
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		bs := chunk.sliceAt(chunkFR)
		if f.opts.DiskBackedFile {
			if !zeroDiskBacked(int(f.file.Fd()), chunkFR.Start, bs) {
				wroteAll = false
			}
		} else {
			clear(bs)
		}
		return true
	})
	return wroteAll
}

// zeroDiskBacked zeroes bs, which maps the pages of the disk-backed file fd
// that start at offset off. Writing to a page raises SIGBUS if the host cannot
// allocate disk space for it, for example because its filesystem is full.
// Such pages are skipped if they already read as zero, as holes do. They are
// read with pread(2) instead of through bs, since a read fault on a hole can
// also allocate, for example on tmpfs. zeroDiskBacked returns false if it
// skipped any pages, which then remain uncommitted.
func zeroDiskBacked(fd int, off uint64, bs []byte) bool {
	wroteAll := true
	for len(bs) != 0 {
		n, err := safemem.ZeroSeq(safemem.BlockSeqOf(safemem.BlockFromUnsafeSlice(bs)))
		if err == nil {
			return wroteAll
		}
		wroteAll = false
		start := hostarch.PageRoundDown(n)
		end := start + uint64(hostarch.PageSize)
		buf := make([]byte, hostarch.PageSize)
		rn, rerr := unix.Pread(fd, buf, int64(off+start))
		if rerr != nil || rn != len(buf) || slices.ContainsFunc(buf, func(b byte) bool { return b != 0 }) {
			panic(fmt.Sprintf("failed to zero page of disk-backed file: %v", err))
		}
		bs = bs[end:]
		off += end
	}
	return wroteAll
}

func (f *MemoryFile) decommitOrManuallyZero(fr memmap.FileRange) {
	if err := f.decommitFile(fr); err != nil {
		log.Warningf("PERF: Failed to decommit %v: %v; zeroing manually", fr, err)
		// Zero the pages manually. This won't reduce memory usage, but at
		// least ensures that the pages will be zeroed when reallocated.
		f.manuallyZero(fr)
	}
}

// HasUniqueRef returns true if all pages in the given range have exactly one
// reference. A return value of false is inherently racy, but if the caller
// holds a reference on the given range and is preventing other goroutines from
// copying it, then a return value of true is not racy.
//
// Preconditions: At least one reference must be held on all pages in fr.
func (f *MemoryFile) HasUniqueRef(fr memmap.FileRange) bool {
	hasUniqueRef := true
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		unfree := &f.unfreeSmall
		if chunk.huge {
			unfree = &f.unfreeHuge
		}
		unfree.VisitFullRange(fr, func(ufseg unfreeIterator) bool {
			if ufseg.ValuePtr().refs != 1 {
				hasUniqueRef = false
				return false
			}
			return true
		})
		return hasUniqueRef
	})
	return hasUniqueRef
}

// FirstSharedRange returns the first subrange of fr on which more than one
// reference is held, and true if such a subrange exists. As for HasUniqueRef,
// if the caller holds a reference on the given range and is preventing other
// goroutines from copying it, then subranges reported as unshared (i.e. not
// contained in the returned range) are not racy.
//
// Preconditions: At least one reference must be held on all pages in fr.
func (f *MemoryFile) FirstSharedRange(fr memmap.FileRange) (memmap.FileRange, bool) {
	var sr memmap.FileRange
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		unfree := &f.unfreeSmall
		if chunk.huge {
			unfree = &f.unfreeHuge
		}
		cont := true
		unfree.VisitFullRange(chunkFR, func(ufseg unfreeIterator) bool {
			if ufseg.ValuePtr().refs > 1 {
				r := ufseg.Range().Intersect(chunkFR)
				if sr.Length() == 0 {
					sr = r
				} else if sr.End == r.Start {
					sr.End = r.End
				} else {
					cont = false
				}
			} else if sr.Length() != 0 {
				cont = false
			}
			return cont
		})
		// Continue to the next chunk only if no shared range has been found,
		// or if the one found may extend into the next chunk.
		return cont && (sr.Length() == 0 || sr.End == chunkFR.End)
	})
	return sr, sr.Length() != 0
}

// AddFileMapping implements memmap.File.AddFileMapping.
func (f *MemoryFile) AddFileMapping(fms memmap.FileMappingSpace, mr memmap.Uint64Range, offset uint64, at hostarch.AccessType, memCgID uint32) bool {
	if !mr.WellFormed() || mr.Length() == 0 || !hostarch.IsPageAligned(mr.Start) || !hostarch.IsPageAligned(mr.End) || !hostarch.IsPageAligned(offset) {
		panic(fmt.Sprintf("invalid mapping: mr=%v offset=%#x", mr, offset))
	}
	fr := memmap.FileRange{offset, offset + mr.Length()}
	if !fr.WellFormed() {
		panic(fmt.Sprintf("invalid file range: %v", fr))
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.incRefLocked(fr)
	f.addFileMappingLocked(fms, mr, offset)
	return f.haveLowers && f.rangeHasLowerLocked(fr)
}

// RestoreFileMapping re-registers a mapping from offsets mr in fms to offsets
// [offset, offset+mr.Length()) in f during restore, without incrementing page
// reference counts (which are restored from MemoryFile metadata).
//
// If readOnly is true, the mapping is initially read-only in the sense of
// memmap.FileMappingSpace.BeginFileMappingReadOnly.
func (f *MemoryFile) RestoreFileMapping(fms memmap.FileMappingSpace, mr memmap.Uint64Range, offset uint64) bool {
	if !mr.WellFormed() || mr.Length() == 0 || !hostarch.IsPageAligned(mr.Start) || !hostarch.IsPageAligned(mr.End) || !hostarch.IsPageAligned(offset) {
		panic(fmt.Sprintf("invalid mapping: mr=%v offset=%#x", mr, offset))
	}
	fr := memmap.FileRange{offset, offset + mr.Length()}
	if !fr.WellFormed() {
		panic(fmt.Sprintf("invalid file range: %v", fr))
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.addFileMappingLocked(fms, mr, offset)
	if !f.metadataLoaded {
		// LoadFrom will invoke BeginFileMappingReadOnly on any lower-layer
		// ranges once metadata is imported.
		return false
	}
	return f.haveLowers && f.rangeHasLowerLocked(fr)
}

// RemoveFileMapping implements memmap.File.RemoveFileMapping.
func (f *MemoryFile) RemoveFileMapping(fms memmap.FileMappingSpace, mr memmap.Uint64Range, offset uint64) {
	if !mr.WellFormed() || mr.Length() == 0 || !hostarch.IsPageAligned(mr.Start) || !hostarch.IsPageAligned(mr.End) || !hostarch.IsPageAligned(offset) {
		panic(fmt.Sprintf("invalid mapping: mr=%v offset=%#x", mr, offset))
	}
	fr := memmap.FileRange{offset, offset + mr.Length()}
	if !fr.WellFormed() {
		panic(fmt.Sprintf("invalid file range: %v", fr))
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeFileMappingLocked(fms, mr, offset)
	f.decRefLocked(fr)
}

// PinPages implements memmap.File.PinPages.
func (f *MemoryFile) PinPages(fr memmap.FileRange, memCgID uint32) error {
	if !fr.WellFormed() || fr.Length() == 0 || !hostarch.IsPageAligned(fr.Start) || !hostarch.IsPageAligned(fr.End) {
		panic(fmt.Sprintf("invalid range: %v", fr))
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.haveLowers && f.rangeHasLowerLocked(fr) {
		return memmap.CallMakeFileMappingsWritableError{}
	}
	f.incRefLocked(fr)
	f.pagePins += fr.Length() >> hostarch.PageShift
	return nil
}

// UnpinPages implements memmap.File.UnpinPages.
func (f *MemoryFile) UnpinPages(fr memmap.FileRange) {
	if !fr.WellFormed() || fr.Length() == 0 || !hostarch.IsPageAligned(fr.Start) || !hostarch.IsPageAligned(fr.End) {
		panic(fmt.Sprintf("invalid range: %v", fr))
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	npages := fr.Length() >> hostarch.PageShift
	if f.pagePins < npages {
		panic(fmt.Sprintf("UnpinPages(%v) underflowed pagePins=%d", fr, f.pagePins))
	}
	f.pagePins -= npages
	f.decRefLocked(fr)
}

type copyUpRange struct {
	fr    memmap.FileRange
	lower int
}

// MakeFileMappingsWritable implements memmap.File.MakeFileMappingsWritable.
//
// +checklocksexclude:f.copyUpMu
// +checklocksexclude:f.mu
func (f *MemoryFile) MakeFileMappingsWritable(required, optional memmap.FileRange) error {
	if !required.WellFormed() || required.Length() == 0 || !optional.IsSupersetOf(required) || !hostarch.IsPageAligned(required.Start) || !hostarch.IsPageAligned(required.End) || !hostarch.IsPageAligned(optional.Start) || !hostarch.IsPageAligned(optional.End) {
		panic(fmt.Sprintf("invalid ranges: required=%v optional=%v", required, optional))
	}
	if !f.haveLowers {
		return nil
	}

	f.copyUpMu.Lock()
	defer f.copyUpMu.Unlock()

	f.mu.Lock()
	fileSize := uint64(len(f.chunksLoad())) * chunkSize
	if required.Start >= fileSize {
		f.mu.Unlock()
		return nil
	}
	if optional.End > fileSize {
		optional.End = fileSize
	}
	if required.End > fileSize {
		required.End = fileSize
	}

	var (
		copyRanges []copyUpRange
		usedRanges []memmap.FileRange
	)
	addUsedRange := func(r memmap.FileRange) {
		if n := len(usedRanges); n > 0 && usedRanges[n-1].End == r.Start {
			usedRanges[n-1].End = r.End
			return
		}
		usedRanges = append(usedRanges, r)
	}
	addCopyRange := func(r memmap.FileRange, lower int) {
		if n := len(copyRanges); n > 0 && copyRanges[n-1].lower == lower && copyRanges[n-1].fr.End == r.Start {
			copyRanges[n-1].fr.End = r.End
			return
		}
		copyRanges = append(copyRanges, copyUpRange{fr: r, lower: lower})
	}

	chunks := f.chunksLoad()
	chunkStart := required.Start &^ chunkMask
	chunkIdx := int(required.Start / chunkSize)
	for chunkStart < required.End {
		chunkEnd := chunkStart + chunkSize
		chunkBounds := memmap.FileRange{Start: chunkStart, End: chunkEnd}
		chunk := &chunks[chunkIdx]
		chunkReq := required.Intersect(chunkBounds)
		chunkOpt := optional.Intersect(chunkBounds)
		shift := f.copyUpSmallAlignShift
		if chunk.huge {
			shift = f.copyUpHugeAlignShift
		}
		targetFR := alignFileRangeInBounds(chunkReq, chunkOpt, shift)
		unfree := &f.unfreeSmall
		if chunk.huge {
			unfree = &f.unfreeHuge
		}
		for ufseg := unfree.LowerBoundSegment(targetFR.Start); ufseg.Ok() && ufseg.Start() < targetFR.End; ufseg = ufseg.NextSegment() {
			uf := ufseg.ValuePtr()
			if uf.refs == 0 {
				continue
			}
			subFR := ufseg.Range().Intersect(targetFR)
			addUsedRange(subFR)
			if uf.lower >= 0 {
				addCopyRange(subFR, uf.lower)
			}
		}
		chunkStart = chunkEnd
		chunkIdx++
	}

	if len(copyRanges) == 0 {
		if len(usedRanges) == 0 {
			f.mu.Unlock()
			return nil
		}
		endMappings := f.collectFileMappingsLocked(usedRanges)
		f.mu.Unlock()
		for _, m := range endMappings {
			m.fms.EndFileMappingReadOnly(m.mr, f, m.fr)
		}
		return nil
	}

	// Hold temporary references on all ranges being copied up so they cannot
	// become waste while f.mu is unlocked, and collect only mappings covering
	// lower-layer ranges so already-upper-layer neighbors remain writable.
	copyFRs := make([]memmap.FileRange, 0, len(copyRanges))
	for _, cr := range copyRanges {
		f.incRefLocked(cr.fr)
		if n := len(copyFRs); n > 0 && copyFRs[n-1].End == cr.fr.Start {
			copyFRs[n-1].End = cr.fr.End
		} else {
			copyFRs = append(copyFRs, cr.fr)
		}
	}
	beginMappings := f.collectFileMappingsLocked(copyFRs)
	f.mu.Unlock()

	dropTempRefs := func() {
		for _, cr := range copyRanges {
			f.decRef(cr.fr)
		}
	}

	for _, m := range beginMappings {
		if err := m.fms.BeginFileMappingReadOnly(m.mr, f, m.fr); err != nil {
			dropTempRefs()
			return err
		}
	}

	// Copy data from lower layers to the upper layer.
	for _, cr := range copyRanges {
		var copyErr error
		f.forEachChunk(cr.fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
			src := chunk.lowerSliceAt(cr.lower, chunkFR)
			dst := chunk.sliceAt(chunkFR)
			if f.opts.DiskBackedFile {
				if _, err := safemem.CopySeq(
					safemem.BlockSeqOf(safemem.BlockFromUnsafeSlice(dst)),
					safemem.BlockSeqOf(safemem.BlockFromSafeSlice(src)),
				); err != nil {
					copyErr = err
					return false
				}
			} else {
				copy(dst, src)
			}
			return true
		})
		if copyErr != nil {
			dropTempRefs()
			return copyErr
		}
	}

	// Transition copied ranges to the upper layer.
	f.mu.Lock()
	for _, cr := range copyRanges {
		f.forEachChunk(cr.fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
			unfree := &f.unfreeSmall
			if chunk.huge {
				unfree = &f.unfreeHuge
			}
			unfree.MutateFullRange(chunkFR, func(ufseg unfreeIterator) bool {
				ufseg.ValuePtr().lower = -1
				return true
			})
			return true
		})
	}
	endMappings := f.collectFileMappingsLocked(usedRanges)
	f.mu.Unlock()

	for _, m := range endMappings {
		m.fms.EndFileMappingReadOnly(m.mr, f, m.fr)
	}
	dropTempRefs()
	return nil
}

func alignFileRangeInBounds(req, bounds memmap.FileRange, shift uint8) memmap.FileRange {
	if shift >= 64 {
		return bounds
	}
	mask := (uint64(1) << shift) - 1
	start := max(req.Start&^mask, bounds.Start)
	end := bounds.End
	if alignedEnd := (req.End + mask) &^ mask; alignedEnd >= req.End && alignedEnd < end {
		end = alignedEnd
	}
	return memmap.FileRange{Start: start, End: end}
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) rangeHasLowerLocked(fr memmap.FileRange) bool {
	hasLower := false
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		unfree := &f.unfreeSmall
		if chunk.huge {
			unfree = &f.unfreeHuge
		}
		for ufseg := unfree.LowerBoundSegment(chunkFR.Start); ufseg.Ok() && ufseg.Start() < chunkFR.End; ufseg = ufseg.NextSegment() {
			if uf := ufseg.ValuePtr(); uf.refs > 0 && uf.lower >= 0 {
				hasLower = true
				return false
			}
		}
		return true
	})
	return hasLower
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) forEachUsedLayerRangeLocked(fr memmap.FileRange, fn func(segFR memmap.FileRange, lower int) bool) {
	var (
		havePending bool
		pendingFR   memmap.FileRange
		pendingLow  int
	)
	emit := func(r memmap.FileRange, lower int) bool {
		if !havePending {
			havePending = true
			pendingFR = r
			pendingLow = lower
			return true
		}
		if pendingLow == lower && pendingFR.End == r.Start {
			pendingFR.End = r.End
			return true
		}
		if !fn(pendingFR, pendingLow) {
			havePending = false
			return false
		}
		pendingFR = r
		pendingLow = lower
		return true
	}

	stopped := false
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		unfree := &f.unfreeSmall
		if chunk.huge {
			unfree = &f.unfreeHuge
		}
		cur := chunkFR.Start
		for ufseg := unfree.LowerBoundSegment(chunkFR.Start); ufseg.Ok() && ufseg.Start() < chunkFR.End; ufseg = ufseg.NextSegment() {
			segFR := ufseg.Range().Intersect(chunkFR)
			if cur < segFR.Start {
				if !emit(memmap.FileRange{Start: cur, End: segFR.Start}, -1) {
					stopped = true
					return false
				}
			}
			lower := ufseg.ValuePtr().lower
			if ufseg.ValuePtr().refs == 0 {
				lower = -1
			}
			if !emit(segFR, lower) {
				stopped = true
				return false
			}
			cur = segFR.End
		}
		if cur < chunkFR.End {
			if !emit(memmap.FileRange{Start: cur, End: chunkFR.End}, -1) {
				stopped = true
				return false
			}
		}
		return true
	})
	if !stopped && havePending {
		fn(pendingFR, pendingLow)
	}
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) forEachUpperSubrangeLocked(fr memmap.FileRange, fn func(memmap.FileRange)) {
	if !f.haveLowers {
		fn(fr)
		return
	}
	f.forEachUsedLayerRangeLocked(fr, func(segFR memmap.FileRange, lower int) bool {
		if lower < 0 {
			fn(segFR)
		}
		return true
	})
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) incRefLocked(fr memmap.FileRange) {
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		unfree := &f.unfreeSmall
		if chunk.huge {
			unfree = &f.unfreeHuge
		}
		unfree.MutateFullRange(chunkFR, func(ufseg unfreeIterator) bool {
			uf := ufseg.ValuePtr()
			if uf.refs <= 0 {
				panic(fmt.Sprintf("incRefLocked(%v) called with %d references on pages %v", fr, uf.refs, ufseg.Range()))
			}
			uf.refs++
			return true
		})
		return true
	})
}

func (f *MemoryFile) decRef(fr memmap.FileRange) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decRefLocked(fr)
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) decRefLocked(fr memmap.FileRange) {
	if f.preserveUpperOnExit.Load() {
		return
	}
	haveWaste := false
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		unwaste := &f.unwasteSmall
		unfree := &f.unfreeSmall
		if chunk.huge {
			unwaste = &f.unwasteHuge
			unfree = &f.unfreeHuge
		}
		unfree.MutateFullRange(chunkFR, func(ufseg unfreeIterator) bool {
			uf := ufseg.ValuePtr()
			if uf.refs <= 0 {
				panic(fmt.Sprintf("decRef(%v) called with %d references on pages %v", fr, uf.refs, ufseg.Range()))
			}
			uf.refs--
			if uf.refs == 0 {
				uf.lower = -1
				// Mark these pages as waste.
				wasteFR := ufseg.Range()
				unwaste.RemoveFullRange(wasteFR)
				haveWaste = true
				// Reclassify waste memory as System until it's recycled or
				// released.
				f.memAcct.MutateFullRange(wasteFR, func(maseg memAcctIterator) bool {
					ma := maseg.ValuePtr()
					if f.opts.MemoryAccounting.isAccounted(ma.knownCommitted) {
						usage.MemoryAccounting.Move(maseg.Range().Length(), usage.System, ma.kind, ma.memCgID)
					}
					ma.kind = usage.System
					ma.wasteOrReleasing = true
					return true
				})
				// Cancel any pending async load on waste pages.
				if apl := f.asyncPageLoad.Load(); apl != nil {
					apl.cancelWasteLoad(wasteFR)
				}
			}
			return true
		})
		return true
	})

	// Wake the releaser if we marked any pages as waste. Leave this until just
	// before unlocking f.mu.
	if haveWaste && !f.haveWaste {
		f.haveWaste = true
		f.releaseCond.Signal()
	}
}

// releaserMain implements the releaser goroutine.
func (f *MemoryFile) releaserMain() {
	f.mu.Lock()
MainLoop:
	for {
		for !f.haveWaste {
			if f.destroyed {
				f.releaserDestroyLocked()
				f.mu.Unlock()
				// This must be called without holding f.mu to avoid circular lock
				// ordering.
				if f.stopNotifyPressure != nil {
					f.stopNotifyPressure()
				}
				return
			}
			if f.opts.DelayedEviction == DelayedEvictionEnabled && !f.opts.UseHostMemcgPressure {
				// No work to do. Evict any pending evictable allocations to
				// get more waste pages before going to sleep.
				f.startEvictionsLocked()
			}
			f.releaseCond.Wait() // releases f.mu while waiting
		}
		// Huge pages are relatively rare and expensive due to fragmentation
		// and the cost of compaction. Fragmentation is expected to increase
		// over time. Most allocations are done upwards, with the main
		// exception being thread stacks. So we expect lower offsets to weakly
		// correlate with older allocations, which are more likely to actually
		// be hugepage-backed. Thus, release from unwasteSmall before
		// unwasteHuge, and higher offsets before lower ones.
		for i, unwaste := range []*unwasteSet{&f.unwasteSmall, &f.unwasteHuge} {
			if uwgap := unwaste.LastLargeEnoughGap(1); uwgap.Ok() {
				fr := uwgap.Range()
				// Linux serializes fallocate()s on shmem files, so limit the amount we
				// release at once to avoid starving Decommit().
				const maxReleasingBytes = 128 << 20 // 128 MB
				if fr.Length() > maxReleasingBytes {
					fr.Start = fr.End - maxReleasingBytes
				}
				unwaste.Insert(uwgap, fr, unwasteInfo{})
				f.releaseLocked(fr, i == 1)
				continue MainLoop
			}
		}
		f.haveWaste = false
	}
}

// Preconditions: f.mu must be locked; it may be unlocked and reacquired.
func (f *MemoryFile) releaseLocked(fr memmap.FileRange, huge bool) {
	defer func() {
		if f.opts.MemoryAccounting == MemoryAccountingAllocated {
			f.acctAllocatedBytes.Add(^(fr.Length() - 1))
		}
		maseg := f.memAcct.LowerBoundSegmentSplitBefore(fr.Start)
		for maseg.Ok() && maseg.Start() < fr.End {
			maseg = f.memAcct.SplitAfter(maseg, fr.End)
			ma := maseg.ValuePtr()
			if ma.kind != usage.System {
				panic(fmt.Sprintf("waste pages %v have unexpected kind %v\n%s", maseg.Range(), ma.kind, f.stringLocked()))
			}
			malen := maseg.Range().Length()
			if ma.knownCommitted {
				f.knownCommittedBytes -= malen
			}
			if f.opts.MemoryAccounting.isAccounted(ma.knownCommitted) {
				usage.MemoryAccounting.Dec(malen, ma.kind, ma.memCgID)
			}
			maseg = f.memAcct.Remove(maseg).NextSegment()
		}
	}()

	if !huge {
		// Decommit the range being released, then mark the released range as
		// freed.
		if !f.destroyed {
			f.mu.Unlock()
			f.decommitOrManuallyZero(fr)
			f.mu.Lock()
		}
		f.unfreeSmall.RemoveFullRange(fr)
		return
	}

	// Handle huge pages and sub-release.

	firstHugeStart := hostarch.HugePageRoundDown(fr.Start)
	lastHugeStart := hostarch.HugePageRoundDown(fr.End - 1)
	firstHugeEnd := firstHugeStart + uint64(hostarch.HugePageSize)
	lastHugeEnd := lastHugeStart + uint64(hostarch.HugePageSize)
	if firstHugeStart == lastHugeStart {
		// All of fr falls within a single huge page.
		oldSubrel := f.subreleased[firstHugeStart]
		incSubrel := fr.Length() >> hostarch.PageShift
		newSubrel := oldSubrel + incSubrel
		if newSubrel == pagesPerHugePage() {
			// Free this huge page.
			//
			// When a small page within a hugepage-backed allocation is
			// individually deallocated (becomes waste), we decommit it to
			// reduce memory usage (and for consistency with legacy behavior).
			// This requires the host to split the containing huge page, if one
			// exists. khugepaged may later re-assemble the containing huge
			// page, implicitly re-committing previously-decommitted small
			// pages as a result.
			//
			// Thus: When a huge page is freed, ensure that the whole huge page
			// is decommitted rather than just the final small page(s), to
			// ensure that we leave behind an uncommitted hugepage-sized range
			// with no re-committed small pages.
			if oldSubrel != 0 {
				delete(f.subreleased, firstHugeStart)
			}
			hugeFR := memmap.FileRange{firstHugeStart, firstHugeEnd}
			if !f.destroyed {
				f.mu.Unlock()
				f.decommitOrManuallyZero(hugeFR)
				f.mu.Lock()
			}
			f.unfreeHuge.RemoveFullRange(hugeFR)
		} else {
			f.subreleased[firstHugeStart] = newSubrel
			if !f.destroyed {
				f.mu.Unlock()
				f.decommitOrManuallyZero(fr)
				f.mu.Lock()
			}
		}
		return
	}

	// fr spans at least two huge pages. Resolve sub-release in the first and
	// last huge pages; any huge pages in between are decommitted/freed in
	// full.
	var (
		decommitFR memmap.FileRange
		freeFR     memmap.FileRange
	)
	if fr.Start == firstHugeStart {
		decommitFR.Start = firstHugeStart
		freeFR.Start = firstHugeStart
	} else {
		oldSubrel := f.subreleased[firstHugeStart]
		incSubrel := (firstHugeEnd - fr.Start) >> hostarch.PageShift
		newSubrel := oldSubrel + incSubrel
		if newSubrel == pagesPerHugePage() {
			if oldSubrel != 0 {
				delete(f.subreleased, firstHugeStart)
			}
			decommitFR.Start = firstHugeStart
			freeFR.Start = firstHugeStart
		} else {
			decommitFR.Start = fr.Start
			freeFR.Start = firstHugeEnd
		}
	}
	if fr.End == lastHugeEnd {
		decommitFR.End = lastHugeEnd
		freeFR.End = lastHugeEnd
	} else {
		oldSubrel := f.subreleased[lastHugeStart]
		incSubrel := (fr.End - lastHugeStart) >> hostarch.PageShift
		newSubrel := oldSubrel + incSubrel
		if newSubrel == pagesPerHugePage() {
			if oldSubrel != 0 {
				delete(f.subreleased, lastHugeStart)
			}
			decommitFR.End = lastHugeEnd
			freeFR.End = lastHugeEnd
		} else {
			decommitFR.End = fr.End
			freeFR.End = lastHugeStart
		}
	}
	if !f.destroyed {
		f.mu.Unlock()
		f.decommitOrManuallyZero(decommitFR)
		f.mu.Lock()
	}
	if freeFR.Length() != 0 {
		f.unfreeHuge.RemoveFullRange(freeFR)
	}
}

// MapInternal implements memmap.File.MapInternal.
func (f *MemoryFile) MapInternal(required, optional memmap.FileRange, at hostarch.AccessType) (uint64, safemem.BlockSeq, error) {
	if !required.WellFormed() || required.Length() == 0 || !optional.IsSupersetOf(required) {
		panic(fmt.Sprintf("invalid ranges: required=%v optional=%v", required, optional))
	}
	if at.Execute {
		return 0, safemem.BlockSeq{}, linuxerr.EACCES
	}

	fr := optional
	if amfl := f.asyncPageLoad.Load(); amfl != nil {
		var err error
		fr, err = amfl.resolveLoadedRange(required, optional, true /* alignOnlyIfFullOptional */)
		if err != nil {
			return 0, safemem.BlockSeq{}, err
		}
	}

	if f.haveLowers {
		reqPages := memmap.FileRange{
			Start: hostarch.PageRoundDown(required.Start),
			End:   hostarch.MustPageRoundUp(required.End),
		}
		optPages := memmap.FileRange{
			Start: hostarch.PageRoundDown(fr.Start),
			End:   hostarch.MustPageRoundUp(fr.End),
		}
		f.mu.Lock()
		if at.Write {
			hasLowerInReq := false
			f.forEachUsedLayerRangeLocked(optPages, func(segFR memmap.FileRange, lower int) bool {
				if lower < 0 {
					return true
				}
				if segFR.Overlaps(reqPages) {
					hasLowerInReq = true
					return false
				}
				if segFR.End <= reqPages.Start {
					if segFR.End > fr.Start {
						fr.Start = segFR.End
					}
				} else if segFR.Start >= reqPages.End {
					if segFR.Start < fr.End {
						fr.End = segFR.Start
					}
					return false
				}
				return true
			})
			f.mu.Unlock()
			if hasLowerInReq {
				return 0, safemem.BlockSeq{}, memmap.CallMakeFileMappingsWritableError{}
			}
		} else {
			var (
				haveFirst  bool
				firstBlock safemem.Block
				moreBlocks []safemem.Block
			)
			addSlice := func(bs []byte) {
				b := safemem.BlockFromSafeSlice(bs)
				if !haveFirst {
					haveFirst = true
					firstBlock = b
					return
				}
				if moreBlocks == nil {
					moreBlocks = []safemem.Block{firstBlock, b}
				} else {
					moreBlocks = append(moreBlocks, b)
				}
			}
			f.forEachChunk(optPages, func(chunk *chunkInfo, chunkOptPages memmap.FileRange) bool {
				unfree := &f.unfreeSmall
				if chunk.huge {
					unfree = &f.unfreeHuge
				}
				var (
					haveRun bool
					runFR   memmap.FileRange
					runLow  int
				)
				flushRun := func() {
					if !haveRun {
						return
					}
					subFR := runFR.Intersect(fr)
					if subFR.Length() != 0 {
						if runLow < 0 {
							addSlice(chunk.sliceAt(subFR))
						} else {
							addSlice(chunk.lowerSliceAt(runLow, subFR))
						}
					}
					haveRun = false
				}
				addRun := func(r memmap.FileRange, lower int) {
					if !haveRun {
						haveRun = true
						runFR = r
						runLow = lower
						return
					}
					if runLow == lower && runFR.End == r.Start {
						runFR.End = r.End
						return
					}
					flushRun()
					haveRun = true
					runFR = r
					runLow = lower
				}
				cur := chunkOptPages.Start
				for ufseg := unfree.LowerBoundSegment(chunkOptPages.Start); ufseg.Ok() && ufseg.Start() < chunkOptPages.End; ufseg = ufseg.NextSegment() {
					segFR := ufseg.Range().Intersect(chunkOptPages)
					if cur < segFR.Start {
						addRun(memmap.FileRange{Start: cur, End: segFR.Start}, -1)
					}
					lower := ufseg.ValuePtr().lower
					if ufseg.ValuePtr().refs == 0 {
						lower = -1
					}
					addRun(segFR, lower)
					cur = segFR.End
				}
				if cur < chunkOptPages.End {
					addRun(memmap.FileRange{Start: cur, End: chunkOptPages.End}, -1)
				}
				flushRun()
				return true
			})
			f.mu.Unlock()
			if moreBlocks != nil {
				return fr.Start, safemem.BlockSeqFromSlice(moreBlocks), nil
			}
			return fr.Start, safemem.BlockSeqOf(firstBlock), nil
		}
	}

	chunks := ((fr.End + chunkMask) / chunkSize) - (fr.Start / chunkSize)
	if chunks == 1 {
		// Avoid an unnecessary slice allocation.
		var seq safemem.BlockSeq
		f.forEachMappingSlice(fr, func(bs []byte) {
			seq = safemem.BlockSeqOf(safemem.BlockFromSafeSlice(bs))
		})
		return fr.Start, seq, nil
	}
	blocks := make([]safemem.Block, 0, chunks)
	f.forEachMappingSlice(fr, func(bs []byte) {
		blocks = append(blocks, safemem.BlockFromSafeSlice(bs))
	})
	return fr.Start, safemem.BlockSeqFromSlice(blocks), nil
}

// forEachMappingSlice invokes fn on a sequence of byte slices that
// collectively map all bytes in fr.
func (f *MemoryFile) forEachMappingSlice(fr memmap.FileRange, fn func([]byte)) {
	f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
		fn(chunk.sliceAt(chunkFR))
		return true
	})
}

// MarkEvictable allows f to request memory deallocation by calling
// user.Evict(er) in the future.
//
// Redundantly marking an already-evictable range as evictable has no effect.
func (f *MemoryFile) MarkEvictable(user EvictableMemoryUser, er EvictableRange) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.evictable[user]
	if !ok {
		info = &evictableMemoryUserInfo{}
		f.evictable[user] = info
	}
	gap := info.ranges.LowerBoundGap(er.Start)
	for gap.Ok() && gap.Start() < er.End {
		gapER := gap.Range().Intersect(er)
		if gapER.Length() == 0 {
			gap = gap.NextGap()
			continue
		}
		gap = info.ranges.Insert(gap, gapER, evictableRangeSetValue{}).NextGap()
	}
	if !info.evicting {
		switch f.opts.DelayedEviction {
		case DelayedEvictionDisabled:
			// Kick off eviction immediately.
			f.startEvictionGoroutineLocked(user, info)
		case DelayedEvictionEnabled:
			if !f.opts.UseHostMemcgPressure {
				// Ensure that the releaser goroutine is running, so that it
				// can start eviction when necessary.
				f.releaseCond.Signal()
			}
		}
	}
}

// MarkUnevictable informs f that user no longer considers er to be evictable,
// so the MemoryFile should no longer call user.Evict(er). Note that, per
// EvictableMemoryUser.Evict's documentation, user.Evict(er) may still be
// called even after MarkUnevictable returns due to race conditions, and
// implementations of EvictableMemoryUser must handle this possibility.
//
// Redundantly marking an already-unevictable range as unevictable has no
// effect.
func (f *MemoryFile) MarkUnevictable(user EvictableMemoryUser, er EvictableRange) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.evictable[user]
	if !ok {
		return
	}
	info.ranges.RemoveRange(er)
	// We can only remove info if there's no eviction goroutine running on its
	// behalf.
	if !info.evicting && info.ranges.IsEmpty() {
		delete(f.evictable, user)
	}
}

// MarkAllUnevictable informs f that user no longer considers any offsets to be
// evictable. It otherwise has the same semantics as MarkUnevictable.
func (f *MemoryFile) MarkAllUnevictable(user EvictableMemoryUser) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.evictable[user]
	if !ok {
		return
	}
	info.ranges.RemoveAll()
	// We can only remove info if there's no eviction goroutine running on its
	// behalf.
	if !info.evicting {
		delete(f.evictable, user)
	}
}

// ShouldCacheEvictable returns true if f is meaningfully delaying evictions of
// evictable memory, such that it may be advantageous to cache data in
// evictable memory. The value returned by ShouldCacheEvictable may change
// between calls.
func (f *MemoryFile) ShouldCacheEvictable() bool {
	return f.opts.DelayedEviction == DelayedEvictionManual || f.opts.UseHostMemcgPressure
}

// commitScanIntervalRatio is the minimum ratio of the interval between
// consecutive scans for committed pages to the duration of the preceding
// scan, limiting scanning to 1/commitScanIntervalRatio of a CPU. It trades
// scanning cost against how far usage.MemoryAccounting may lag: scans cost
// tens of milliseconds for tens of GB of memory, but seconds once a sandbox
// commits hundreds of GB. If the previous scan took 2 seconds, the next scan
// will be delayed by at least 16 seconds.
const commitScanIntervalRatio = 8

// UpdateUsage attempts to bring the memory usage statistics in
// usage.MemoryAccounting up to date. If memCgIDs is nil, all the pages
// will be scanned. Else only the pages which belong to the memory cgroup ids
// in memCgIDs will be scanned and the memory usage will be updated.
//
// Scanning is throttled, so statistics may lag page commitment by an
// unbounded amount; only callers that tolerate stale statistics may use
// UpdateUsage.
func (f *MemoryFile) UpdateUsage(memCgIDs map[uint32]struct{}) error {
	if f.opts.MemoryAccounting != MemoryAccountingCommitted {
		// Commitment state isn't needed for memory accounting in other modes.
		return nil
	}
	if memCgIDs == nil && f.ongoingCommitScan.Load() {
		return nil
	}

	// If we already know of every committed page, skip scanning.
	currentUsage, err := f.TotalUsage()
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if currentUsage == f.knownCommittedBytes {
		return nil
	}

	if f.isSaving {
		log.Debugf("pgalloc.MemoryFile.UpdateUsage() inhibited during MemoryFile save")
		return nil
	}

	// Linux updates usage values at CONFIG_HZ, so scanning more frequently is
	// never useful. Scanning is also far more expensive for us than it is for
	// Linux: pages are committed by the host kernel without our involvement,
	// so each scan must ask the host about every page not already known to be
	// committed, making it O(uncommitted pages). So scanning is throttled
	// proportional to the previous scan duration to avoid excessive CPU usage.
	startTime := time.Now()
	if memCgIDs == nil {
		if startTime.Before(f.nextCommitScan) || f.ongoingCommitScan.Load() {
			return nil
		}
		f.ongoingCommitScan.Store(true)
	}
	err = f.updateUsageLocked(memCgIDs)
	if memCgIDs == nil {
		f.ongoingCommitScan.Store(false)
	}
	scanTime := time.Since(startTime)
	if memCgIDs == nil {
		f.nextCommitScan = startTime.Add(max(linux.ClockTick, scanTime*commitScanIntervalRatio))
	}

	if _, ok := err.(updateUsageDuringSaveErr); ok {
		log.Debugf("pgalloc.MemoryFile.UpdateUsage() inhibited during MemoryFile save")
		return nil
	}
	if log.IsLogging(log.Debug) {
		log.Debugf("UpdateUsage: took %v, currentUsage=%d knownCommittedBytes=%d",
			scanTime, currentUsage, f.knownCommittedBytes)
	}
	return err
}

// updateUsageLocked attempts to detect commitment of previously-uncommitted
// pages, and updates memory accounting to reflect newly-committed pages.
//
// Precondition: f.mu must be held; it may be unlocked and reacquired.
// +checklocks:f.mu
func (f *MemoryFile) updateUsageLocked(memCgIDs map[uint32]struct{}) error {
	// Track if anything changed to elide the merge. f.SaveTo() holds an
	// iterator into f.memAcct across f.mu unlocks, so don't merge while saving.
	changedAny := false
	defer func() {
		if changedAny && !f.isSaving {
			f.memAcct.MergeAll()
		}
	}()

	// Reused mincore buffer.
	var buf []byte

	maseg := f.memAcct.FirstSegment()
	unscannedStart := uint64(0)
	for maseg.Ok() {
		ma := maseg.ValuePtr()
		if ma.wasteOrReleasing {
			// Skip scanning of waste and releasing pages. This isn't
			// necessarily correct, since !knownCommitted may have become
			// committed after the last call to updateUsageLocked(), then
			// transitioned from used to waste. However, this is consistent
			// with legacy behavior.
			maseg = maseg.NextSegment()
			continue
		}
		if ma.knownCommitted {
			// Known-committed pages remain known-committed until they are
			// decommitted.
			maseg = maseg.NextSegment()
			continue
		}

		// Scan the pages of the given memCgID only. This will avoid scanning
		// the whole memory file when the memory usage is required only for a
		// specific cgroup. The total memory usage of all cgroups can be
		// obtained when memCgIDs is nil.
		if memCgIDs != nil {
			if _, ok := memCgIDs[ma.memCgID]; !ok {
				maseg = maseg.NextSegment()
				continue
			}
		}

		fr := maseg.Range()
		if fr.Start < unscannedStart {
			fr.Start = unscannedStart
		}
		var checkErr error
		f.forEachChunk(fr, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
			s := chunk.sliceAt(chunkFR)

			// Ensure that we have sufficient buffer for the call (one byte per
			// page). The length of s must be page-aligned.
			bufLen := len(s) >> hostarch.PageShift
			if len(buf) < bufLen {
				buf = make([]byte, bufLen)
			}

			// Query for new pages in core.
			// NOTE(b/165896008): mincore might take a really long time. So
			// unlock f.mu while mincore runs.
			lastCommitSeq := f.commitSeq
			f.commitSeq++
			f.mu.Unlock() // +checklocksforce
			err := mincore(s, buf)
			f.mu.Lock()
			if err != nil {
				checkErr = err
				return false
			}

			// Reconcile internal state with buf. Since we temporarily dropped
			// f.mu, f.isSaving and f.memAcct may have changed, and maseg/ma
			// are no longer valid. If wasCommitted is false, then we are
			// marking ranges that are now committed; otherwise, we are marking
			// ranges that are now uncommitted.
			if f.isSaving {
				checkErr = updateUsageDuringSaveErr{}
				return false
			}
			maseg = f.memAcct.LowerBoundSegment(chunkFR.Start)
			for i := 0; i < bufLen; {
				if buf[i]&0x1 == 0 {
					i++
					continue
				}
				// Scan to the end of this newly-committed range.
				j := i + 1
				for ; j < bufLen; j++ {
					if buf[j]&0x1 == 0 {
						break
					}
				}
				commitFR := memmap.FileRange{
					Start: chunkFR.Start + uint64(i)<<hostarch.PageShift,
					End:   chunkFR.Start + uint64(j)<<hostarch.PageShift,
				}
				// Advance maseg to commitFR.Start.
				for maseg.Ok() && maseg.End() <= commitFR.Start {
					maseg = maseg.NextSegment()
				}
				// Update pages overlapping commitFR, but don't mark ranges as
				// committed if they might have raced with decommit.
				// updateUsageLocked is only called under
				// MemoryAccountingCommitted, where f.haveLowers is false.
				for maseg.Ok() && maseg.Start() < commitFR.End {
					if ma := maseg.ValuePtr(); !ma.wasteOrReleasing && !ma.knownCommitted && ma.commitSeq <= lastCommitSeq {
						maseg = f.memAcct.Isolate(maseg, commitFR)
						ma := maseg.ValuePtr()
						amount := maseg.Range().Length()
						ma.knownCommitted = true
						ma.commitSeq = 0
						f.knownCommittedBytes += amount
						usage.MemoryAccounting.Inc(amount, ma.kind, ma.memCgID)
						changedAny = true
					}
					if maseg.End() > commitFR.End {
						break
					}
					maseg = maseg.NextSegment()
				}
				// Continue scanning for changed pages.
				i = j + 1
			}

			// Don't continue to the next chunk, since while f.mu was unlocked
			// its memory accounting state could have changed completely.
			// Instead, continue the outer loop with the first segment after
			// chunkFR.End.
			maseg = f.memAcct.LowerBoundSegment(chunkFR.End)
			unscannedStart = chunkFR.End
			return false
		})
		if checkErr != nil {
			return checkErr
		}
	}

	return nil
}

type updateUsageDuringSaveErr struct{}

// Error implements error.Error.
func (updateUsageDuringSaveErr) Error() string {
	return "pgalloc.MemoryFile.UpdateUsage() called during MemoryFile save"
}

// TotalUsage returns application memory usage backed by this MemoryFile. If
// MemoryAccountingCommitted is in effect, TotalUsage includes memory usage
// that may not be accounted until a future call to UpdateUsage.
func (f *MemoryFile) TotalUsage() (uint64, error) {
	switch f.opts.MemoryAccounting {
	case MemoryAccountingCommitted:
		// Stat the underlying file to discover the underlying usage. stat(2)
		// always reports the allocated block count in units of 512 bytes. This
		// includes pages in the page cache and swapped pages.
		var stat unix.Stat_t
		if err := unix.Fstat(int(f.file.Fd()), &stat); err != nil {
			return 0, err
		}
		return uint64(stat.Blocks * 512), nil

	case MemoryAccountingAllocated:
		return f.acctAllocatedBytes.Load(), nil

	case MemoryAccountingDisabled:
		return 0, nil
	}
	panic(fmt.Sprintf("invalid MemoryAccountingMode: %v", f.opts.MemoryAccounting))
}

// TotalSize returns the current size of the backing file in bytes, which is an
// upper bound on the amount of memory that can currently be allocated from the
// MemoryFile. The value returned by TotalSize is permitted to change.
func (f *MemoryFile) TotalSize() uint64 {
	return uint64(len(f.chunksLoad())) * chunkSize
}

// File returns the backing file.
func (f *MemoryFile) File() *os.File {
	return f.file
}

// DataFDs implements memmap.File.DataFDs.
func (f *MemoryFile) DataFDs(required, optional memmap.FileRange, at hostarch.AccessType) (memmap.FDRangeSeq, error) {
	if !required.WellFormed() || required.Length() == 0 || !optional.IsSupersetOf(required) || !hostarch.IsPageAligned(required.Start) || !hostarch.IsPageAligned(required.End) || !hostarch.IsPageAligned(optional.Start) || !hostarch.IsPageAligned(optional.End) {
		panic(fmt.Sprintf("invalid ranges: required=%v optional=%v", required, optional))
	}
	fr := optional
	if amfl := f.asyncPageLoad.Load(); amfl != nil {
		var err error
		fr, err = amfl.resolveLoadedRange(required, optional, false /* alignOnlyIfFullOptional */)
		if err != nil {
			return memmap.FDRangeSeq{}, err
		}
	}

	if !f.haveLowers {
		return memmap.FDRangeSeqOf(memmap.FDRange{
			FD:        int(f.file.Fd()),
			FileRange: fr,
		}), nil
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if at.Write {
		clamped := fr
		hasLowerInReq := false
		f.forEachUsedLayerRangeLocked(fr, func(segFR memmap.FileRange, lower int) bool {
			if lower < 0 {
				return true
			}
			if segFR.Overlaps(required) {
				hasLowerInReq = true
				return false
			}
			if segFR.End <= required.Start {
				if segFR.End > clamped.Start {
					clamped.Start = segFR.End
				}
			} else if segFR.Start >= required.End {
				if segFR.Start < clamped.End {
					clamped.End = segFR.Start
				}
				return false
			}
			return true
		})
		if hasLowerInReq {
			return memmap.FDRangeSeq{}, memmap.CallMakeFileMappingsWritableError{}
		}
		return memmap.FDRangeSeqOf(memmap.FDRange{
			FD:        int(f.file.Fd()),
			FileRange: clamped,
		}), nil
	}

	var (
		haveCur bool
		cur     memmap.FDRange
		haveOne bool
		first   memmap.FDRange
		more    []memmap.FDRange
	)
	emitFDR := func(fdr memmap.FDRange) {
		if !haveOne {
			haveOne = true
			first = fdr
			return
		}
		if more == nil {
			more = []memmap.FDRange{first, fdr}
		} else {
			more = append(more, fdr)
		}
	}
	f.forEachUsedLayerRangeLocked(fr, func(segFR memmap.FileRange, lower int) bool {
		fd := int(f.file.Fd())
		if lower >= 0 {
			fd = int(f.lowers[lower].file.Fd())
		}
		if !haveCur {
			haveCur = true
			cur = memmap.FDRange{FD: fd, FileRange: segFR}
			return true
		}
		if cur.FD == fd && cur.End == segFR.Start {
			cur.End = segFR.End
			return true
		}
		if cur.End <= required.Start {
			// Discard ranges entirely preceding required that have a different
			// FD from required.Start.
			cur = memmap.FDRange{FD: fd, FileRange: segFR}
			return true
		}
		emitFDR(cur)
		if cur.End >= required.End {
			haveCur = false
			return false
		}
		cur = memmap.FDRange{FD: fd, FileRange: segFR}
		return true
	})
	if haveCur && cur.End > required.Start {
		emitFDR(cur)
	}
	if more != nil {
		return memmap.FDRangeSeqFromSlice(more), nil
	}
	return memmap.FDRangeSeqOf(first), nil
}

// FDs implements memmap.File.FDs.
func (f *MemoryFile) FDs() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	fds := make([]int, 0, 1+len(f.lowers))
	if f.file != nil {
		fds = append(fds, int(f.file.Fd()))
	}
	for _, ll := range f.lowers {
		fds = append(fds, int(ll.file.Fd()))
	}
	return fds
}

// IsDiskBacked returns true if f is backed by a file on disk.
func (f *MemoryFile) IsDiskBacked() bool {
	return f.opts.DiskBackedFile
}

// HugepagesEnabled returns true if the MemoryFile expects to back allocations
// for which AllocOpts.Huge == true with huge pages.
func (f *MemoryFile) HugepagesEnabled() bool {
	return f.opts.ExpectHugepages
}

// String implements fmt.Stringer.String.
func (f *MemoryFile) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stringLocked()
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) stringLocked() string {
	var b strings.Builder
	fmt.Fprintf(&b, "unwasteSmall:\n%s", &f.unwasteSmall)
	if f.opts.ExpectHugepages {
		fmt.Fprintf(&b, "unwasteHuge:\n%s", &f.unwasteHuge)
	}
	fmt.Fprintf(&b, "unfreeSmall:\n%s", &f.unfreeSmall)
	if f.opts.ExpectHugepages {
		fmt.Fprintf(&b, "unfreeHuge:\n%s", &f.unfreeHuge)
		fmt.Fprintf(&b, "subreleased:\n")
		for off, pgs := range f.subreleased {
			fmt.Fprintf(&b, "- %#x: %d\n", off, pgs)
		}
	}
	fmt.Fprintf(&b, "memAcct:\n%s", &f.memAcct)
	return b.String()
}

// StartEvictions requests that f evict all evictable allocations. It does not
// wait for eviction to complete; for this, see MemoryFile.WaitForEvictions.
func (f *MemoryFile) StartEvictions() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.startEvictionsLocked()
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) startEvictionsLocked() bool {
	startedAny := false
	for user, info := range f.evictable {
		// Don't start multiple goroutines to evict the same user's
		// allocations.
		if !info.evicting {
			f.startEvictionGoroutineLocked(user, info)
			startedAny = true
		}
	}
	return startedAny
}

// Preconditions:
//   - info == f.evictable[user].
//   - !info.evicting.
//   - f.mu must be locked.
func (f *MemoryFile) startEvictionGoroutineLocked(user EvictableMemoryUser, info *evictableMemoryUserInfo) {
	info.evicting = true
	f.evictionWG.Add(1)
	go func() { // S/R-SAFE: f.evictionWG
		defer f.evictionWG.Done()
		for {
			f.mu.Lock()
			info, ok := f.evictable[user]
			if !ok {
				// This shouldn't happen: only this goroutine is permitted
				// to delete this entry.
				f.mu.Unlock()
				panic(fmt.Sprintf("evictableMemoryUserInfo for EvictableMemoryUser %v deleted while eviction goroutine running", user))
			}
			if info.ranges.IsEmpty() {
				delete(f.evictable, user)
				f.mu.Unlock()
				return
			}
			// Evict from the end of info.ranges, under the assumption that
			// if ranges in user start being used again (and are
			// consequently marked unevictable), such uses are more likely
			// to start from the beginning of user.
			seg := info.ranges.LastSegment()
			er := seg.Range()
			info.ranges.Remove(seg)
			// user.Evict() must be called without holding f.mu to avoid
			// circular lock ordering.
			f.mu.Unlock()
			user.Evict(context.Background(), er)
		}
	}()
}

// WaitForEvictions blocks until f is no longer evicting any evictable
// allocations.
func (f *MemoryFile) WaitForEvictions() {
	f.evictionWG.Wait()
}

type unwasteSetFunctions struct{}

func (unwasteSetFunctions) MinKey() uint64 {
	return 0
}

func (unwasteSetFunctions) MaxKey() uint64 {
	return math.MaxUint64
}

func (unwasteSetFunctions) ClearValue(val *unwasteInfo) {
}

func (unwasteSetFunctions) Merge(_ memmap.FileRange, val1 unwasteInfo, _ memmap.FileRange, val2 unwasteInfo) (unwasteInfo, bool) {
	return val1, val1 == val2
}

func (unwasteSetFunctions) Split(_ memmap.FileRange, val unwasteInfo, _ uint64) (unwasteInfo, unwasteInfo) {
	return val, val
}

type unfreeSetFunctions struct{}

func (unfreeSetFunctions) MinKey() uint64 {
	return 0
}

func (unfreeSetFunctions) MaxKey() uint64 {
	return math.MaxUint64
}

func (unfreeSetFunctions) ClearValue(val *unfreeInfo) {
}

func (unfreeSetFunctions) Merge(_ memmap.FileRange, val1 unfreeInfo, _ memmap.FileRange, val2 unfreeInfo) (unfreeInfo, bool) {
	return val1, val1 == val2
}

func (unfreeSetFunctions) Split(_ memmap.FileRange, val unfreeInfo, _ uint64) (unfreeInfo, unfreeInfo) {
	return val, val
}

type memAcctSetFunctions struct{}

func (memAcctSetFunctions) MinKey() uint64 {
	return 0
}

func (memAcctSetFunctions) MaxKey() uint64 {
	return math.MaxUint64
}

func (memAcctSetFunctions) ClearValue(val *memAcctInfo) {
}

func (memAcctSetFunctions) Merge(_ memmap.FileRange, val1 memAcctInfo, _ memmap.FileRange, val2 memAcctInfo) (memAcctInfo, bool) {
	return val1, val1 == val2
}

func (memAcctSetFunctions) Split(_ memmap.FileRange, val memAcctInfo, _ uint64) (memAcctInfo, memAcctInfo) {
	return val, val
}

// evictableRangeSetValue is the value type of evictableRangeSet.
type evictableRangeSetValue struct{}

type evictableRangeSetFunctions struct{}

func (evictableRangeSetFunctions) MinKey() uint64 {
	return 0
}

func (evictableRangeSetFunctions) MaxKey() uint64 {
	return math.MaxUint64
}

func (evictableRangeSetFunctions) ClearValue(val *evictableRangeSetValue) {
}

func (evictableRangeSetFunctions) Merge(_ EvictableRange, _ evictableRangeSetValue, _ EvictableRange, _ evictableRangeSetValue) (evictableRangeSetValue, bool) {
	return evictableRangeSetValue{}, true
}

func (evictableRangeSetFunctions) Split(_ EvictableRange, _ evictableRangeSetValue, _ uint64) (evictableRangeSetValue, evictableRangeSetValue) {
	return evictableRangeSetValue{}, evictableRangeSetValue{}
}

// fileMapping is an entry in fileMappingSet's value slice.
//
// +stateify savable
type fileMapping struct {
	fms     memmap.FileMappingSpace `state:"nosave"`
	mrStart uint64
}

type fileMappingRange struct {
	fms memmap.FileMappingSpace
	mr  memmap.Uint64Range
	fr  memmap.FileRange
}

type fileMappingSetFunctions struct{}

func (fileMappingSetFunctions) MinKey() uint64 {
	return 0
}

func (fileMappingSetFunctions) MaxKey() uint64 {
	return math.MaxUint64
}

func (fileMappingSetFunctions) ClearValue(val *[]fileMapping) {
	*val = nil
}

func (fileMappingSetFunctions) Merge(fr1 memmap.FileRange, val1 []fileMapping, _ memmap.FileRange, val2 []fileMapping) ([]fileMapping, bool) {
	if len(val1) != len(val2) {
		return nil, false
	}
	len1 := fr1.Length()
	for i := range val1 {
		if val1[i].fms != val2[i].fms || val1[i].mrStart+len1 != val2[i].mrStart {
			return nil, false
		}
	}
	return val1, true
}

func (fileMappingSetFunctions) Split(fr memmap.FileRange, val []fileMapping, split uint64) ([]fileMapping, []fileMapping) {
	delta := split - fr.Start
	val2 := make([]fileMapping, len(val))
	for i, e := range val {
		val2[i] = fileMapping{
			fms:     e.fms,
			mrStart: e.mrStart + delta,
		}
	}
	return val, val2
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) addFileMappingLocked(fms memmap.FileMappingSpace, mr memmap.Uint64Range, offset uint64) {
	if f.opts.MemoryAccounting == MemoryAccountingCommitted {
		return
	}
	fr := memmap.FileRange{Start: offset, End: offset + mr.Length()}
	seg, gap := f.fileMappings.Find(fr.Start)
	for {
		switch {
		case seg.Ok() && seg.Start() < fr.End:
			seg = f.fileMappings.Isolate(seg, fr)
			mrOff := mr.Start + (seg.Start() - fr.Start)
			old := seg.Value()
			updated := make([]fileMapping, len(old)+1)
			copy(updated, old)
			updated[len(old)] = fileMapping{fms: fms, mrStart: mrOff}
			*seg.ValuePtr() = updated
			seg, gap = seg.NextNonEmpty()
		case gap.Ok() && gap.Start() < fr.End:
			insFR := gap.Range().Intersect(fr)
			mrOff := mr.Start + (insFR.Start - fr.Start)
			seg = f.fileMappings.Insert(gap, insFR, []fileMapping{{fms: fms, mrStart: mrOff}})
			seg, gap = seg.NextNonEmpty()
		default:
			f.fileMappings.MergeInsideRange(fr)
			f.fileMappings.MergeOutsideRange(fr)
			return
		}
	}
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) removeFileMappingLocked(fms memmap.FileMappingSpace, mr memmap.Uint64Range, offset uint64) {
	if f.opts.MemoryAccounting == MemoryAccountingCommitted {
		return
	}
	fr := memmap.FileRange{Start: offset, End: offset + mr.Length()}
	for seg := f.fileMappings.LowerBoundSegment(fr.Start); seg.Ok() && seg.Start() < fr.End; {
		seg = f.fileMappings.Isolate(seg, fr)
		mrOff := mr.Start + (seg.Start() - fr.Start)
		old := seg.Value()
		idx := -1
		for i, e := range old {
			if e.fms == fms && e.mrStart == mrOff {
				idx = i
				break
			}
		}
		if idx < 0 {
			seg = seg.NextSegment()
			continue
		}
		if len(old) == 1 {
			seg = f.fileMappings.Remove(seg).NextSegment()
			continue
		}
		updated := make([]fileMapping, 0, len(old)-1)
		updated = append(updated, old[:idx]...)
		updated = append(updated, old[idx+1:]...)
		*seg.ValuePtr() = updated
		seg = seg.NextSegment()
	}
	f.fileMappings.MergeInsideRange(fr)
	f.fileMappings.MergeOutsideRange(fr)
}

// Preconditions: f.mu must be locked.
func (f *MemoryFile) collectFileMappingsLocked(frs []memmap.FileRange) []fileMappingRange {
	var out []fileMappingRange
	for _, fr := range frs {
		for seg := f.fileMappings.LowerBoundSegment(fr.Start); seg.Ok() && seg.Start() < fr.End; seg = seg.NextSegment() {
			subFR := seg.Range().Intersect(fr)
			delta := subFR.Start - seg.Start()
			for _, e := range seg.Value() {
				subMR := memmap.Uint64Range{
					Start: e.mrStart + delta,
					End:   e.mrStart + delta + subFR.Length(),
				}
				merged := false
				for i := len(out) - 1; i >= 0; i-- {
					if out[i].fr.End < subFR.Start {
						break
					}
					if out[i].fms == e.fms && out[i].mr.End == subMR.Start && out[i].fr.End == subFR.Start {
						out[i].mr.End = subMR.End
						out[i].fr.End = subFR.End
						merged = true
						break
					}
				}
				if !merged {
					out = append(out, fileMappingRange{
						fms: e.fms,
						mr:  subMR,
						fr:  subFR,
					})
				}
			}
		}
	}
	return out
}
