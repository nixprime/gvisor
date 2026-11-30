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

// Package memmap defines semantics for memory mappings.
package memmap

import (
	"fmt"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/safemem"
)

// Mappable represents a memory-mappable object, a mutable mapping from uint64
// offsets to (File, uint64 File offset) pairs.
//
// See mm/mm.go for Mappable's place in the lock order.
//
// All Mappable methods have the following preconditions:
//   - hostarch.AddrRanges and MappableRanges must be non-empty (Length() != 0).
//   - hostarch.Addrs and Mappable offsets must be page-aligned.
type Mappable interface {
	// AddMapping notifies the Mappable of a mapping from addresses ar in ms to
	// offsets [offset, offset+ar.Length()) in this Mappable.
	//
	// The writable flag indicates whether the backing data for a Mappable can
	// be modified through the mapping. Effectively, this means a shared mapping
	// where Translate may be called with at.Write == true. This is a property
	// established at mapping creation and must remain constant throughout the
	// lifetime of the mapping.
	//
	// Preconditions: offset+ar.Length() does not overflow.
	AddMapping(ctx context.Context, ms MappingSpace, ar hostarch.AddrRange, offset uint64, writable bool) error

	// RemoveMapping notifies the Mappable of the removal of a mapping from
	// addresses ar in ms to offsets [offset, offset+ar.Length()) in this
	// Mappable.
	//
	// Preconditions:
	//	* offset+ar.Length() does not overflow.
	//	* The removed mapping must exist. writable must match the
	//		corresponding call to AddMapping.
	RemoveMapping(ctx context.Context, ms MappingSpace, ar hostarch.AddrRange, offset uint64, writable bool)

	// CopyMapping notifies the Mappable of an attempt to copy a mapping in ms
	// from srcAR to dstAR. For most Mappables, this is equivalent to
	// AddMapping. Note that it is possible that srcAR.Length() != dstAR.Length(),
	// and also that srcAR.Length() == 0.
	//
	// CopyMapping is only called when a mapping is copied within a given
	// MappingSpace; it is analogous to Linux's vm_operations_struct::mremap.
	//
	// Preconditions:
	//	* offset+srcAR.Length() and offset+dstAR.Length() do not overflow.
	//	* The mapping at srcAR must exist. writable must match the
	//		corresponding call to AddMapping.
	CopyMapping(ctx context.Context, ms MappingSpace, srcAR, dstAR hostarch.AddrRange, offset uint64, writable bool) error

	// Translate returns the Mappable's current mappings for at least the range
	// of offsets specified by required, and at most the range of offsets
	// specified by optional. at is the set of access types that may be
	// performed using the returned Translations. It returns a non-nil error
	// explaining why iff not all required offsets are translated.
	//
	// Translations are valid until invalidated by a callback to
	// MappingSpace.InvalidateTranslations or until the caller removes its
	// mapping of the translated range. Mappable implementations must ensure
	// that AddFileMapping and PinPages may be called on all pages in a File
	// that may be the result of a valid Translation.
	//
	// Preconditions:
	//	* required.Length() > 0.
	//	* optional.IsSupersetOf(required).
	//	* required and optional must be page-aligned.
	//	* The caller must have established a mapping for all of the queried
	//		offsets via a previous call to AddMapping.
	//	* The caller is responsible for ensuring that calls to Translate
	//		synchronize with invalidation.
	//
	// Postconditions: See CheckTranslateResult.
	Translate(ctx context.Context, required, optional MappableRange, at hostarch.AccessType) ([]Translation, error)

	// MayUseHugepages returns true if hugepage-aligned ranges in the Mappable
	// may be backed by huge pages.
	MayUseHugepages() bool

	// InvalidateUnsavable requests that the Mappable invalidate Translations
	// that cannot be preserved across save/restore.
	//
	// Invariant: InvalidateUnsavable never races with concurrent calls to any
	// other Mappable methods.
	InvalidateUnsavable(ctx context.Context) error
}

// Translations are returned by Mappable.Translate.
type Translation struct {
	// Source is the translated range in the Mappable.
	Source MappableRange

	// File is the mapped file.
	File File

	// Offset is the offset into File at which this Translation begins.
	Offset uint64

	// Perms is the set of permissions for which platform.AddressSpace.MapFile
	// and platform.AddressSpace.MapInternal on this Translation is permitted.
	Perms hostarch.AccessType
}

// FileRange returns the FileRange represented by t.
func (t Translation) FileRange() FileRange {
	return FileRange{t.Offset, t.Offset + t.Source.Length()}
}

// CheckTranslateResult returns an error if (ts, terr) does not satisfy all
// postconditions for Mappable.Translate(required, optional, at).
//
// Preconditions: Same as Mappable.Translate.
func CheckTranslateResult(required, optional MappableRange, at hostarch.AccessType, ts []Translation, terr error) error {
	// Verify that the inputs to Mappable.Translate were valid.
	if !required.WellFormed() || required.Length() == 0 {
		panic(fmt.Sprintf("invalid required range: %v", required))
	}
	if !hostarch.Addr(required.Start).IsPageAligned() || !hostarch.Addr(required.End).IsPageAligned() {
		panic(fmt.Sprintf("unaligned required range: %v", required))
	}
	if !optional.IsSupersetOf(required) {
		panic(fmt.Sprintf("optional range %v is not a superset of required range %v", optional, required))
	}
	if !hostarch.Addr(optional.Start).IsPageAligned() || !hostarch.Addr(optional.End).IsPageAligned() {
		panic(fmt.Sprintf("unaligned optional range: %v", optional))
	}

	// The first Translation must include required.Start.
	if len(ts) != 0 && !ts[0].Source.Contains(required.Start) {
		return fmt.Errorf("first Translation %+v does not cover start of required range %v", ts[0], required)
	}
	for i, t := range ts {
		if !t.Source.WellFormed() || t.Source.Length() == 0 {
			return fmt.Errorf("Translation %+v has invalid Source", t)
		}
		if !hostarch.Addr(t.Source.Start).IsPageAligned() || !hostarch.Addr(t.Source.End).IsPageAligned() {
			return fmt.Errorf("Translation %+v has unaligned Source", t)
		}
		if t.File == nil {
			return fmt.Errorf("Translation %+v has nil File", t)
		}
		if !hostarch.Addr(t.Offset).IsPageAligned() {
			return fmt.Errorf("Translation %+v has unaligned Offset", t)
		}
		// Translations must be contiguous and in increasing order of
		// Translation.Source.
		if i > 0 && ts[i-1].Source.End != t.Source.Start {
			return fmt.Errorf("Translation %+v and Translation %+v are not contiguous", ts[i-1], t)
		}
		// At least part of each Translation must be required.
		if t.Source.Intersect(required).Length() == 0 {
			return fmt.Errorf("Translation %+v lies entirely outside required range %v", t, required)
		}
		// Translations must be constrained to the optional range.
		if !optional.IsSupersetOf(t.Source) {
			return fmt.Errorf("Translation %+v lies outside optional range %v", t, optional)
		}
		// Each Translation must permit a superset of requested accesses.
		if !t.Perms.SupersetOf(at) {
			return fmt.Errorf("Translation %+v does not permit all requested access types %v", t, at)
		}
	}
	// Translate must return a non-nil error iff the set of Translations does
	// not cover the entire required range.
	if terr == nil {
		if len(ts) == 0 {
			return fmt.Errorf("no Translations and no error")
		}
		if t := ts[len(ts)-1]; !t.Source.Contains(required.End - 1) {
			return fmt.Errorf("last Translation %+v does not reach end of required range %v, but Translate returned no error", t, required)
		}
	} else {
		if len(ts) != 0 && ts[len(ts)-1].Source.Contains(required.End-1) {
			return fmt.Errorf("translations %+v cover entire required range %v, but Translate returned error %v", ts, required, terr)
		}
	}
	return nil
}

// BusError may be returned by implementations of Mappable.Translate for errors
// that should result in SIGBUS delivery if they cause application page fault
// handling to fail.
type BusError struct {
	// Err is the original error.
	Err error
}

// Error implements error.Error.
func (b *BusError) Error() string {
	return fmt.Sprintf("BusError: %v", b.Err.Error())
}

// MappableRange represents a range of uint64 offsets into a Mappable.
//
// type MappableRange <generated using go_generics>

// String implements fmt.Stringer.String.
func (mr MappableRange) String() string {
	return fmt.Sprintf("[%#x, %#x)", mr.Start, mr.End)
}

// MappingSpace represents a mutable mapping from hostarch.Addrs to (Mappable,
// uint64 offset) pairs.
type MappingSpace interface {
	// InvalidateTranslations is called to notify the MappingSpace that values
	// returned by previous calls to Mappable.Translate for offsets mapped by
	// addresses in ar are no longer valid.
	//
	// InvalidateTranslations must not take any locks preceding
	// mm.MemoryManager.activeMu in the lock order.
	//
	// Preconditions:
	//	* ar.Length() != 0.
	//	* ar must be page-aligned.
	InvalidateTranslations(ar hostarch.AddrRange, opts InvalidateTranslationsOpts)
}

// InvalidateTranslationsOpts holds options to
// MappingSpace.InvalidateTranslations.
type InvalidateTranslationsOpts struct {
	// InvalidatePrivate is true if private pages in the invalidated region
	// should also be discarded, causing their data to be lost.
	InvalidatePrivate bool
}

// MappingIdentity controls the lifetime of a Mappable, and provides
// information about the Mappable for /proc/[pid]/maps. It is distinct from
// Mappable because all Mappables that are coherent must compare equal to
// support the implementation of shared futexes, but different
// MappingIdentities may represent the same Mappable, in the same way that
// multiple fs.Files may represent the same fs.Inode. (This similarity is not
// coincidental; fs.File implements MappingIdentity, and some
// fs.InodeOperations implement Mappable.)
type MappingIdentity interface {
	// IncRef increments the MappingIdentity's reference count.
	IncRef()

	// DecRef decrements the MappingIdentity's reference count.
	DecRef(ctx context.Context)

	// MappedName returns the application-visible name shown in
	// /proc/[pid]/maps.
	MappedName(ctx context.Context) string

	// DeviceID returns the device number shown in /proc/[pid]/maps.
	DeviceID() uint64

	// InodeID returns the inode number shown in /proc/[pid]/maps.
	InodeID() uint64

	// Msync has the same semantics as fs.FileOperations.Fsync(ctx,
	// int64(mr.Start), int64(mr.End-1), fs.SyncData).
	// (fs.FileOperations.Fsync() takes an inclusive end, but mr.End is
	// exclusive, hence mr.End-1.) It is defined rather than Fsync so that
	// implementers don't need to depend on the fs package for fs.SyncType.
	Msync(ctx context.Context, mr MappableRange) error
}

// MLockMode specifies the memory locking behavior of a memory mapping.
type MLockMode int

// Note that the ordering of MLockModes is significant; see
// mm.MemoryManager.defMLockMode.
const (
	// MLockNone specifies that a mapping has no memory locking behavior.
	//
	// This must be the zero value for MLockMode.
	MLockNone MLockMode = iota

	// MLockEager specifies that a mapping is memory-locked, as by mlock() or
	// similar. Pages in the mapping should be made, and kept, resident in
	// physical memory as soon as possible.
	//
	// As of this writing, MLockEager does not cause memory-locking to be
	// requested from the host; it only affects the sentry's memory management
	// behavior.
	//
	// MLockEager is analogous to Linux's VM_LOCKED.
	MLockEager

	// MLockLazy specifies that a mapping is memory-locked, as by mlock() or
	// similar. Pages in the mapping should be kept resident in physical memory
	// once they have been made resident due to e.g. a page fault.
	//
	// As of this writing, MLockLazy does not cause memory-locking to be
	// requested from the host; in fact, it has virtually no effect, except for
	// interactions between mlocked pages and other syscalls.
	//
	// MLockLazy is analogous to Linux's VM_LOCKED | VM_LOCKONFAULT.
	MLockLazy
)

// MMapOpts specifies a request to create a memory mapping.
type MMapOpts struct {
	// Length is the length of the mapping.
	Length uint64

	// MappingIdentity controls the lifetime of Mappable, and provides
	// properties of the mapping shown in /proc/[pid]/maps. If MMapOpts is used
	// to successfully create a memory mapping, a reference is taken on
	// MappingIdentity.
	MappingIdentity MappingIdentity

	// Mappable is the Mappable to be mapped. If Mappable is nil, the mapping
	// is anonymous. If Mappable is not nil, it must remain valid as long as a
	// reference is held on MappingIdentity.
	Mappable Mappable

	// Offset is the offset into Mappable to map. If Mappable is nil, Offset is
	// ignored.
	Offset uint64

	// Addr is the suggested address for the mapping.
	Addr hostarch.Addr

	// Fixed specifies whether this is a fixed mapping (it must be located at
	// Addr).
	Fixed bool

	// Unmap specifies whether existing mappings in the range being mapped may
	// be replaced. If Unmap is true, Fixed must be true.
	Unmap bool

	// NoReplace is true if MAP_FIXED_NOREPLACE semantics apply: the mapping
	// must be located at Addr, and EEXIST (rather than ENOMEM) is returned if
	// any mapping already exists in the range. If NoReplace is true, Fixed
	// must be true and Unmap must be false.
	NoReplace bool

	// If Map32Bit is true, all addresses in the created mapping must fit in a
	// 32-bit integer. (Note that the "end address" of the mapping, i.e. the
	// address of the first byte *after* the mapping, need not fit in a 32-bit
	// integer.) Map32Bit is ignored if Fixed is true.
	Map32Bit bool

	// Perms is the set of permissions to the applied to this mapping.
	Perms hostarch.AccessType

	// MaxPerms limits the set of permissions that may ever apply to this
	// mapping. If Mappable is not nil, all memmap.Translations returned by
	// Mappable.Translate must support all accesses in MaxPerms.
	//
	// Preconditions: MaxAccessType should be an effective AccessType, as
	// access cannot be limited beyond effective AccessTypes.
	MaxPerms hostarch.AccessType

	// Private is true if writes to the mapping should be propagated to a copy
	// that is exclusive to the MemoryManager.
	Private bool

	// GrowsDown is true if the mapping should be automatically expanded
	// downward on guard page faults.
	GrowsDown bool

	// Stack is equivalent to MAP_STACK, which has no mandatory semantics in
	// Linux.
	Stack bool

	// PlatformEffect controls the synchronous effect of this call on the
	// underlying platform.AddressSpace.
	PlatformEffect MMapPlatformEffect

	// MLockMode specifies the memory locking behavior of the mapping.
	MLockMode MLockMode

	// Name is the name used for the mapping in /proc/[pid]/maps. If Name is
	// empty, MappingIdentity.MappedName() will be used instead.
	//
	// TODO(jamieliu): Replace entirely with MappingIdentity?
	Name string

	// NameMut controls the effect of prctl(PR_SET_VMA, PR_SET_VMA_ANON_NAME)
	// on this mapping.
	NameMut NameMut

	// Force means to skip validation checks of Addr and Length. It can be
	// used to create special mappings below mm.layout.MinAddr and
	// mm.layout.MaxAddr. It has to be used with caution.
	//
	// If Force is true, Unmap and Fixed must be true.
	Force bool

	// If RequirePlatformEffect is false, PlatformEffect is best-effort;
	// failure to create mappings in the platform.AddressSpace are silently
	// ignored. If RequirePlatformEffect is true, failure to create mappings in
	// the platform.AddressSpace cause MMap() to fail. (If PlatformEffect is
	// PlatformEffectDefault, RequirePlatformEffect is ignored.)
	RequirePlatformEffect bool

	// SentryOwnedContent indicates the sentry exclusively controls the
	// underlying memory backing the mapping thus the memory content is
	// guaranteed not to be modified outside the sentry's purview.
	SentryOwnedContent bool

	// If EagerForkCopy is true, private pages in the mapping are copied into
	// the child immediately on fork, rather than being shared as COW
	// between the parent and the child. This guarantees that later writes to
	// the mapping never need to break COW, which replaces the pages
	// backing the mapping and unmaps the pages from the platform.AddressSpace.
	EagerForkCopy bool

	// If Sealed is true, the application may not unmap, remap, change the
	// protections of, discard the contents of, madvise, or map over the
	// mapping. Attempts to do so fail with EPERM. This is reserved for
	// sentry-managed mapping within the application's address
	// space (i.e. usertrap table). Seals are inherited across
	// fork.
	Sealed bool
}

// NameMut is the type of MMapOpts.NameMut.
type NameMut uint8

// Possible values for MMapOpts.NameMut:
const (
	// NameMutDisallowed indicates that PR_SET_VMA_ANON_NAME should fail.
	NameMutDisallowed NameMut = iota

	// NameMutAnon indicates that PR_SET_VMA_ANON_NAME should succeed, and
	// treat the mapping as private anonymous memory.
	NameMutAnon

	// NameMutAnonShmem indicates that PR_SET_VMA_ANON_NAME should succeed, and
	// treat the mapping as shared anonymous memory.
	NameMutAnonShmem
)

// MMapPlatformEffect is the type of MMapOpts.PlatformEffect.
type MMapPlatformEffect uint8

// Possible values for MMapOpts.PlatformEffect:
const (
	// PlatformEffectDefault indicates that no specific behavior is requested
	// from the platform.
	PlatformEffectDefault MMapPlatformEffect = iota

	// PlatformEffectPopulate indicates that platform mappings should be
	// established for all pages in the mapping.
	PlatformEffectPopulate

	// PlatformEffectCommit is like PlatformEffectPopulate, but also requests
	// that the platform eagerly commit resources to the mapping, as in
	// platform.AddressSpace.MapFile(precommit=true).
	PlatformEffectCommit
)

// File represents a host file that may be mapped into a platform.AddressSpace.
type File interface {
	// AddFileMapping notifies the File of a mapping from offsets mr in fms to
	// offsets [offset, offset+mr.Length()) in this File. at is the maximum set
	// of permissions that may be passed to a call to DataFDs or MapInternal
	// that depends on this mapping.
	//
	// (fms, mr) may be simultaneously mapped to multiple ranges in the same
	// File, as long as no mapped FileRanges overlap.
	//
	// If readOnly is true, the mapping is initially read-only in the sense of
	// FileMappingSpace.BeginFileMappingReadOnly. Note that readOnly can be true
	// even if at.Write is true.
	//
	// Preconditions:
	//	* mr and offset must be page-aligned.
	//	* mr.Length() > 0.
	//	* All pages in [offset, offset+mr.Length()) must have at least one
	//		existing mapping or pin. (The File interface does not provide a way
	//		to acquire an initial mapping or pin; implementers may define
	//		mechanisms for doing so.)
	AddFileMapping(fms FileMappingSpace, mr Uint64Range, offset uint64, at hostarch.AccessType, memCgID uint32) (readOnly bool)

	// RemoveFileMapping notifies the File of the removal of a mapping from
	// offsets mr in fms to offsets [offset, offset+mr.Length()) in this File.
	//
	// Preconditions: As for AddFileMapping.
	RemoveFileMapping(fms FileMappingSpace, mr Uint64Range, offset uint64)

	// PinPages notifies the File that it cannot call
	// FileMappingSpace.BeginFileMappingReadOnly on pages in fr. PinPages may be
	// called multiple times for the same page, requiring an equal number of
	// calls to UnpinPages to undo.
	//
	// Preconditions:
	//	* fr must be page-aligned.
	//	* fr.Length() > 0.
	//	* All pages in fr must have at least one existing mapping or pin. (The
	//		File interface does not provide a way to acquire an initial mapping
	//		or pin; implementers may define mechanisms for doing so.)
	PinPages(fr FileRange, memCgID uint32) error

	// UnpinPages undoes the effect of a previous call to PinPages.
	//
	// Preconditions: As for PinPages.
	UnpinPages(fr FileRange)

	// MakeFileMappingsWritable causes the File to call
	// FileMappingSpace.EndFileMappingReadOnly for all mappings of at least the
	// range of offsets in the File specified by required, and at most the range
	// of offsets specified by optional.
	//
	// Due to lock ordering constraints, MakeFileMappingsWritable may be called
	// on pages for which the caller has neither a mapping nor a pin;
	// implementations must silently no-op this case.
	//
	// Preconditions:
	//	* required.Length() > 0.
	//	* optional.IsSupersetOf(required).
	//	* required and optional must be page-aligned.
	//	* The caller must not hold mm.MemoryManager.activeMu or any subsequent
	//		locks in the lock order.
	//	* A previous call to PinPages, DataFDs, or MapInternal returned a
	//		CallMakeFileMappingsWritableError.
	MakeFileMappingsWritable(required, optional FileRange) error

	// MapInternal returns a mapping of at least the range of offsets in the
	// File specified by required, and at most the range of offsets specified by
	// optional, in the caller's address space. If !bs.IsEmpty(), it is a
	// mapping of offsets [start, start+bs.NumBytes()).
	//
	// Note that neither required nor optional need be page-aligned.
	//
	// Preconditions:
	//	* required.Length() > 0.
	//	* optional.IsSupersetOf(required).
	//
	// Postconditions:
	//	* If !bs.IsEmpty(), start <= required.Start < start+bs.NumBytes(), i.e.
	//		bs spans at least one required byte.
	//	* err is non-nil iff [start, start+bs.NumBytes()) is not a superset of
	//		required (i.e. bs does not span all of required).
	//	* The returned mapping is valid until either all File mappings and pins
	//		on the given pages are dropped, or
	//		FileMappingSpace.EndFileMappingReadOnly is called on a mapped page.
	MapInternal(required, optional FileRange, at hostarch.AccessType) (start uint64, bs safemem.BlockSeq, err error)

	// MemoryType returns the memory type that must be used by page table
	// entries mapping memory returned by MapInternal. Most implementations of
	// File can embed DefaultMemoryType to obtain an appropriate implementation
	// of MemoryType.
	//
	// Preconditions:
	//	* MapInternal() returned a non-empty BlockSeq.
	MemoryType() hostarch.MemoryType

	// BufferReadAt reads len(dst) bytes from the file into dst, starting at
	// file offset off. It returns the number of bytes read. Like
	// io.ReaderAt.ReadAt(), it never returns a short read with a nil error.
	//
	// Implementations of File for which MapInternal() never returns
	// BufferedIOFallbackErr can embed NoBufferedIOFallback to obtain an
	// appropriate implementation of BufferReadAt.
	//
	// Preconditions:
	//	* MapInternal() returned a BufferedIOFallbackErr.
	//	* At least one mapping or pin must be held on all read pages.
	BufferReadAt(off uint64, dst []byte) (uint64, error)

	// BufferWriteAt writes len(src) bytes src to the file, starting at file
	// offset off. It returns the number of bytes written. Like
	// io.WriterAt.WriteAt(), it never returns a short write with a nil error.
	//
	// Implementations of File for which MapInternal() never returns
	// BufferedIOFallbackErr can embed NoBufferedIOFallback to obtain an
	// appropriate implementation of BufferWriteAt.
	//
	// Preconditions:
	//	* MapInternal() returned a BufferedIOFallbackErr.
	//	* At least one mapping or pin must be held on all written pages.
	BufferWriteAt(off uint64, src []byte) (uint64, error)

	// DataFDs blocks until at least the range of offsets in the File specified
	// by required, and at most the range of offsets specified by optional,
	// contain valid data, then returns file descriptors and ranges containing
	// valid data.
	//
	// Preconditions:
	//	* required.Length() > 0.
	//	* optional.IsSupersetOf(required).
	//	* required and optional must be page-aligned.
	//
	// Postconditions: See CheckDataFDsResult.
	DataFDs(required, optional FileRange, at hostarch.AccessType) (FDRangeSeq, error)

	// FDs returns all file descriptors represented by the File. The returned
	// file descriptors should not be used to implement
	// platform.AddressSpace.MapFile, since the contents of the File may not be
	// valid; use DataFDs instead.
	//
	// Preconditions:
	//	* Either at least one mapping or pin must be held on at least one page
	//		in the File, or the caller must ensure that the file descriptors
	//		remain valid during and after the call to FDs based on knowledge of
	//		the File implementation.
	FDs() []int
}

// FileMappingSpace represents non-overlapping mappings from Uint64Ranges to
// ranges in Files.
type FileMappingSpace interface {
	// BeginFileMappingReadOnly informs the FileMappingSpace that the mapping
	// at mr established by a previous call to File.AddFileMapping is becoming
	// read-only. If BeginFileMappingReadOnly returns nil, the FileMappingSpace
	// guarantees that no concurrent or future thread will attempt to write to
	// fr in f via its mappings until a following call to
	// EndFileMappingReadOnly. BeginFileMappingReadOnly only returns a non-nil
	// error if it is unable to guarantee this property. EndFileMappingReadOnly
	// additionally indicates that values returned by previous calls to
	// f.MapInternal for pages in fr are no longer valid.
	//
	// Begin/EndFileMappingReadOnly must not take any locks preceding
	// mm.MemoryManager.activeMu in the lock order.
	//
	// Due to lock ordering constraints, Begin/EndFileMappingReadOnly may be
	// called for file mappings that no longer exist; implementations must
	// check that mr still corresponds to a mapping of fr in f.
	BeginFileMappingReadOnly(mr Uint64Range, f File, fr FileRange) error
	EndFileMappingReadOnly(mr Uint64Range, f File, fr FileRange)
}

// CallMakeFileMappingsWritableError is returned (by value) by File.PinPages,
// File.DataFDs, or File.MapInternal when the caller must release locks and
// call File.MakeFileMappingsWritable before retrying.
type CallMakeFileMappingsWritableError struct{}

// Error implements error.Error.
func (CallMakeFileMappingsWritableError) Error() string {
	return "caller must release locks and call memmap.File.MakeFileMappingsWritable"
}

// CheckDataFDsResult returns an error if (fdrs, ferr) does not satisfy all
// postconditions for File.DataFDs(required, optional, at).
//
// Preconditions: Same as File.DataFDs.
func CheckDataFDsResult(required, optional FileRange, fdrs FDRangeSeq, ferr error) error {
	// Verify that the inputs to File.DataFDs were valid.
	if !required.WellFormed() || required.Length() == 0 {
		panic(fmt.Sprintf("invalid required range: %v", required))
	}
	if !hostarch.Addr(required.Start).IsPageAligned() || !hostarch.Addr(required.End).IsPageAligned() {
		panic(fmt.Sprintf("unaligned required range: %v", required))
	}
	if !optional.IsSupersetOf(required) {
		panic(fmt.Sprintf("optional range %v is not a superset of required range %v", optional, required))
	}
	if !hostarch.Addr(optional.Start).IsPageAligned() || !hostarch.Addr(optional.End).IsPageAligned() {
		panic(fmt.Sprintf("unaligned optional range: %v", optional))
	}

	// The first FDRange must include required.Start.
	if !fdrs.IsEmpty() && !fdrs.Head().Contains(required.Start) {
		return fmt.Errorf("first FDRange %+v does not cover start of required range %v", fdrs.Head(), required)
	}
	var prev FDRange
	havePrev := false
	for rem := fdrs; !rem.IsEmpty(); rem = rem.Tail() {
		fdr := rem.Head()
		if !fdr.WellFormed() || fdr.Length() == 0 {
			return fmt.Errorf("FDRange %+v has invalid FileRange", fdr)
		}
		if !hostarch.Addr(fdr.Start).IsPageAligned() || !hostarch.Addr(fdr.End).IsPageAligned() {
			return fmt.Errorf("FDRange %+v has unaligned FileRange", fdr)
		}
		if fdr.FD < 0 {
			return fmt.Errorf("FDRange %+v has invalid FD", fdr)
		}
		// FDRanges must be contiguous and in increasing order of FileRange.
		if havePrev && prev.End != fdr.Start {
			return fmt.Errorf("FDRange %+v and FDRange %+v are not contiguous", prev, fdr)
		}
		// At least part of each FDRange must be required.
		if fdr.Intersect(required).Length() == 0 {
			return fmt.Errorf("FDRange %+v lies entirely outside required range %v", fdr, required)
		}
		// FDRanges must be constrained to the optional range.
		if !optional.IsSupersetOf(fdr.FileRange) {
			return fmt.Errorf("FDRange %+v lies outside optional range %v", fdr, optional)
		}
		prev = fdr
		havePrev = true
	}
	// DataFDs must return a non-nil error iff the set of FDRanges does not
	// cover the entire required range.
	if ferr == nil {
		if !havePrev {
			return fmt.Errorf("no FDRanges and no error")
		}
		if !prev.Contains(required.End - 1) {
			return fmt.Errorf("last FDRange %+v does not reach end of required range %v, but DataFDs returned no error", prev, required)
		}
	} else {
		if havePrev && prev.Contains(required.End-1) {
			return fmt.Errorf("fd ranges %v cover entire required range %v, but DataFDs returned error %v", fdrs, required, ferr)
		}
	}
	return nil
}

// DefaultMemoryType implements File.MemoryType() for implementations of File
// backed by ordinary system memory.
type DefaultMemoryType struct{}

// MemoryType implements File.MemoryType.
func (DefaultMemoryType) MemoryType() hostarch.MemoryType {
	return hostarch.MemoryTypeWriteBack
}

// BufferedIOFallbackErr is returned (by value) by implementations of
// File.MapInternal() that cannot succeed, but can still support memory-mapped
// I/O by falling back to buffered reads and writes.
type BufferedIOFallbackErr struct{}

// Error implements error.Error.
func (BufferedIOFallbackErr) Error() string {
	return "memmap.File.MapInternal() is unsupported, fall back to buffered R/W for internally-mapped I/O"
}

// NoBufferedIOFallback implements File.BufferReadAt() and BufferWriteAt() for
// implementations of File for which MapInternal() never returns
// BufferedIOFallbackErr.
type NoBufferedIOFallback struct{}

// BufferReadAt implements File.BufferReadAt.
func (NoBufferedIOFallback) BufferReadAt(off uint64, dst []byte) (uint64, error) {
	panic("unimplemented: memmap.File.MapInternal() should not have returned BufferedIOFallbackErr")
}

// BufferWriteAt implements File.BufferWriteAt.
func (NoBufferedIOFallback) BufferWriteAt(off uint64, src []byte) (uint64, error) {
	panic("unimplemented: memmap.File.MapInternal() should not have returned BufferedIOFallbackErr")
}

// NoMapInternal implements File.MapInternal(), File.MemoryType(),
// File.BufferReadAt(), and File.BufferWriteAt() for implementations of File
// that do not support MapInternal.
//
// +stateify savable
type NoMapInternal struct {
	NoBufferedIOFallback
}

// MapInternal implements File.MapInternal.
func (NoMapInternal) MapInternal(required, optional FileRange, at hostarch.AccessType) (uint64, safemem.BlockSeq, error) {
	// There is no equivalent to this situation in Linux, and hence no clear
	// errno to return. We choose ENODEV since mmap() returns this in a
	// somewhat similar case (mmap() called on a non-mmappable file), and
	// ENODEV is relatively uncommon (compared to e.g. EINVAL) so it should be
	// somewhat more distinctive if it results in an application-reported
	// error.
	log.Traceback("no memmap.File.MapInternal implementation available, returning ENODEV")
	return 0, safemem.BlockSeq{}, linuxerr.ENODEV
}

// MemoryType implements File.MemoryType.
func (NoMapInternal) MemoryType() hostarch.MemoryType {
	panic("memmap.File.MemoryType called without MapInternal support")
}

// MappableNoTrackMappings implements Mappable.AddMapping,
// Mappable.RemoveMapping, Mappable.CopyMapping, and
// Mappable.InvalidateUnsavable as no-ops. It is used by Mappables representing
// files that can't be truncated or hole-punched, and whose memmap.File and
// offsets remain consistent across save/restore, and therefore don't need to
// track mappings for invalidation.
//
// +stateify savable
type MappableNoTrackMappings struct{}

// AddMapping implements Mappable.AddMapping.
func (MappableNoTrackMappings) AddMapping(ctx context.Context, ms MappingSpace, ar hostarch.AddrRange, offset uint64, writable bool) error {
	return nil
}

// RemoveMapping implements Mappable.RemoveMapping.
func (MappableNoTrackMappings) RemoveMapping(ctx context.Context, ms MappingSpace, ar hostarch.AddrRange, offset uint64, writable bool) {
}

// CopyMapping implements Mappable.CopyMapping.
func (MappableNoTrackMappings) CopyMapping(ctx context.Context, ms MappingSpace, srcAR, dstAR hostarch.AddrRange, offset uint64, writable bool) error {
	return nil
}

// InvalidateUnsavable implements Mappable.InvalidateUnsavable.
func (MappableNoTrackMappings) InvalidateUnsavable(ctx context.Context) error {
	return nil
}

// MappableNoHugepages implements Mappable.MayUseHugepages for Mappables that
// never use huge pages.
//
// +stateify savable
type MappableNoHugepages struct{}

// MayUseHugepages implements Mappable.MayUseHugepages.
func (MappableNoHugepages) MayUseHugepages() bool {
	return false
}

// FileRange represents a range of uint64 offsets into a File.
//
// type FileRange <generated using go_generics>

// String implements fmt.Stringer.String.
func (fr FileRange) String() string {
	return fmt.Sprintf("[%#x, %#x)", fr.Start, fr.End)
}

// Uint64Range represents a range of uint64 offsets.
//
// type Uint64Range <generated using go_generics>

// String implements fmt.Stringer.String.
func (ur Uint64Range) String() string {
	return fmt.Sprintf("[%#x, %#x)", ur.Start, ur.End)
}

// FDRange couples a file descriptor with a FileRange.
type FDRange struct {
	FD int
	FileRange
}

// String implements fmt.Stringer.String.
func (fdr FDRange) String() string {
	return fmt.Sprintf("{FD:%d FileRange:%s}", fdr.FD, fdr.FileRange)
}
