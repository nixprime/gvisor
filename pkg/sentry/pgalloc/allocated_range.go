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
	"context"
	"fmt"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// MemoryFileAllocatedRange owns a memmap.FileRange allocated from a
// MemoryFile.
//
// +stateify savable
type MemoryFileAllocatedRange struct {
	f  *MemoryFile `state:".(checkpoint.ResourceID)"`
	fr memmap.FileRange

	mu allocatedRangeRWMutex `state:"nosave"`
	// +checklocks:mu
	internalMappings safemem.BlockSeq `state:"nosave"`
	// +checklocks:mu
	internalMappingsAT hostarch.AccessType `state:"nosave"`
}

// Allocate initializes alloc by allocating a range of the given length from
// the given MemoryFile.
func (alloc *MemoryFileAllocatedRange) Allocate(f *MemoryFile, length uint64, opts AllocOpts) error {
	fr, err := f.Allocate(alloc, memmap.Uint64Range{0, length}, hostarch.ReadWrite, opts)
	if err != nil {
		if fr.Length() != 0 {
			f.RemoveFileMapping(alloc, memmap.Uint64Range{0, fr.Length()}, fr.Start)
		}
		return err
	}
	alloc.f = f
	alloc.fr = fr
	return nil
}

// Destroy releases resources owned by alloc. No other MemoryFileAllocatedRange
// methods may be called concurrently with or after Destroy.
//
// +checklocksexclude:alloc.mu
func (alloc *MemoryFileAllocatedRange) Destroy() {
	if alloc.fr.Length() == 0 {
		return
	}
	f := alloc.f
	fr := alloc.fr
	f.RemoveFileMapping(alloc, memmap.Uint64Range{0, fr.Length()}, fr.Start)
	alloc.mu.Lock()
	alloc.f = nil
	alloc.fr = memmap.FileRange{}
	alloc.internalMappings = safemem.BlockSeq{}
	alloc.internalMappingsAT = hostarch.NoAccess
	alloc.mu.Unlock()
}

// MemoryFile returns the MemoryFile from which alloc was allocated, or nil if
// alloc is uninitialized or destroyed.
func (alloc *MemoryFileAllocatedRange) MemoryFile() *MemoryFile {
	return alloc.f
}

// FileRange returns the FileRange owned by alloc.
func (alloc *MemoryFileAllocatedRange) FileRange() memmap.FileRange {
	return alloc.fr
}

// WithInternalMappings invokes fn with internal mappings of alloc.fr
// permitting at.
//
// +checklocksexclude:alloc.mu
func (alloc *MemoryFileAllocatedRange) WithInternalMappings(at hostarch.AccessType, fn func(safemem.BlockSeq) error) error {
	alloc.mu.RLock()
	if !alloc.internalMappings.IsEmpty() && alloc.internalMappingsAT.SupersetOf(at) {
		defer alloc.mu.RUnlock()
		return fn(alloc.internalMappings)
	}
	alloc.mu.RUnlock()
	at.Read = true
retry:
	alloc.mu.Lock()
	_, bs, err := alloc.f.MapInternal(alloc.fr, alloc.fr, at)
	if err != nil {
		alloc.mu.Unlock()
		if _, ok := err.(memmap.CallMakeFileMappingsWritableError); ok {
			if err := alloc.f.MakeFileMappingsWritable(alloc.fr, alloc.fr); err != nil {
				return err
			}
			goto retry
		}
		return err
	}
	alloc.internalMappings = bs
	alloc.internalMappingsAT = at
	alloc.mu.DowngradeLock()
	defer alloc.mu.RUnlock()
	return fn(alloc.internalMappings)
}

// BeginFileMappingReadOnly implements memmap.FileMappingSpace.BeginFileMappingReadOnly.
//
// +checklocksexclude:alloc.mu
func (alloc *MemoryFileAllocatedRange) BeginFileMappingReadOnly(mr memmap.Uint64Range, f memmap.File, fr memmap.FileRange) error {
	alloc.mu.Lock()
	defer alloc.mu.Unlock()
	if alloc.f == f && alloc.fr.IsSupersetOf(fr) {
		alloc.internalMappingsAT.Write = false
	}
	return nil
}

// EndFileMappingReadOnly implements memmap.FileMappingSpace.EndFileMappingReadOnly.
//
// +checklocksexclude:alloc.mu
func (alloc *MemoryFileAllocatedRange) EndFileMappingReadOnly(mr memmap.Uint64Range, f memmap.File, fr memmap.FileRange) {
	alloc.mu.Lock()
	defer alloc.mu.Unlock()
	if alloc.f == f && alloc.fr.IsSupersetOf(fr) {
		alloc.internalMappings = safemem.BlockSeq{}
		alloc.internalMappingsAT = hostarch.NoAccess
	}
}

func (alloc *MemoryFileAllocatedRange) saveF() checkpoint.ResourceID {
	if alloc.f == nil {
		if alloc.fr.Length() != 0 {
			panic(fmt.Sprintf("MemoryFileAllocatedRange has non-empty FileRange %v with nil MemoryFile", alloc.fr))
		}
		return checkpoint.ResourceID{}
	}
	if !alloc.f.IsSavable() {
		panic(fmt.Sprintf("can't save MemoryFileAllocatedRange because its MemoryFile is not savable: %v", alloc.f))
	}
	return alloc.f.ResourceID()
}

func (alloc *MemoryFileAllocatedRange) loadF(ctx context.Context, resourceID checkpoint.ResourceID) {
	if !resourceID.Ok() {
		alloc.f = MemoryFileFromContext(ctx)
		return
	}
	mfmap := MemoryFileMapFromContext(ctx)
	mf, ok := mfmap[resourceID]
	if !ok {
		panic(fmt.Sprintf("can't restore MemoryFileAllocatedRange because its MemoryFile's resource ID %q was not found in CtxMemoryFileMap", resourceID))
	}
	alloc.f = mf
}

// afterLoad is invoked by stateify.
func (alloc *MemoryFileAllocatedRange) afterLoad(context.Context) {
	if alloc.fr.Length() == 0 {
		alloc.f = nil
		return
	}
	alloc.f.RestoreFileMapping(alloc, memmap.Uint64Range{0, alloc.fr.Length()}, alloc.fr.Start)
}
