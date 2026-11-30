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

package mm

import (
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// AddressSpace returns the platform.AddressSpace bound to mm.
//
// Preconditions: mm.users != 0.
func (mm *MemoryManager) AddressSpace() platform.AddressSpace {
	return mm.as
}

// PrepareForPtrace prepares mm for ptrace access, preserving this state
// across fork and restore.
//
// Preconditions: The caller must hold a user reference on mm.
func (mm *MemoryManager) PrepareForPtrace(ctx context.Context) error {
	if err := mm.AddressSpace().PrepareForPtrace(ctx, mm); err != nil {
		return err
	}

	mm.activeMu.Lock()
	mm.syscallPatchingDisabled = true
	mm.activeMu.Unlock()
	return nil
}

// UserModifiedGS notifies the address space that the user has modified the GS
// register.
func (mm *MemoryManager) UserModifiedGS(ctx context.Context) error {
	as := mm.AddressSpace()
	if err := as.UserModifiedGS(ctx, mm); err != nil {
		return err
	}

	mm.activeMu.Lock()
	mm.syscallPatchingDisabled = true
	mm.activeMu.Unlock()
	return nil
}

type makeWritableError struct {
	file     memmap.File
	required memmap.FileRange
	optional memmap.FileRange
}

// Error implements error.Error.
func (e makeWritableError) Error() string {
	return memmap.CallMakeFileMappingsWritableError{}.Error()
}

// mapASLocked maps addresses in ar into mm.as. If forWrite is true, the caller
// is attempting a write access to ar, so pma.fileReadOnly is ignored to allow
// AddressSpace.MapFile to return memmap.CallMakeFileMappingsWritableError.
//
// Preconditions:
//   - ar.Length() != 0.
//   - ar must be page-aligned.
//   - pseg == mm.pmas.LowerBoundSegment(ar.Start).
//
// +checklocksread:mm.activeMu
func (mm *MemoryManager) mapASLocked(ctx context.Context, pseg pmaIterator, ar hostarch.AddrRange, forWrite bool, platformEffect memmap.MMapPlatformEffect) error {
	if mm.as == nil {
		return nil
	}
	if platformEffect == memmap.PlatformEffectCommit && ar.Length() > (1<<30) {
		// FIXME(b/445932215, b/445939339): Don't precommit very large ranges
		// via platform.AddressSpace.MapFile() for now, since holding locks
		// while doing so causes problems.
		platformEffect = memmap.PlatformEffectPopulate
	}

	for pseg.Ok() && pseg.Start() < ar.End {
		pma := pseg.ValuePtr()
		pmaAR := pseg.Range()
		reqAR := pmaAR.Intersect(ar)
		// By default, map entire pmas at a time, under the assumption that
		// there is no cost to mapping more of a pma than necessary.
		optAR := pmaAR
		if platformEffect != memmap.PlatformEffectDefault {
			// When explicitly committing, only map ar, since overmapping may
			// incur unexpected resource usage. When explicitly populating, do
			// the same since an underlying device file may be sensitive to the
			// mapped range.
			optAR = reqAR
		}
		perms := pma.effectivePerms
		if pma.needCOW || (pma.fileReadOnly && !forWrite) {
			perms.Write = false
		}
		if perms.Any() { // MapFile precondition
			// If the length of the mapping exceeds singleMapThreshold, call
			// AddressSpace.MapFile() on singleMapThreshold-aligned chunks so
			// we can check ctx.Killed() reasonably frequently.
			const singleMapThreshold = 1 << 30
			precommit := platformEffect == memmap.PlatformEffectCommit
			mm.hasASMappings.Store(true)
			mapChunk := func(thisReqAR, thisOptAR hostarch.AddrRange) error {
				err := mm.as.MapFile(thisOptAR.Start, pma.file, pseg.fileRangeOf(thisReqAR), pseg.fileRangeOf(thisOptAR), perms, precommit)
				if err != nil {
					if _, ok := err.(memmap.CallMakeFileMappingsWritableError); ok {
						if !forWrite {
							roPerms := perms
							roPerms.Write = false
							if roPerms.Any() {
								return mm.as.MapFile(thisOptAR.Start, pma.file, pseg.fileRangeOf(thisReqAR), pseg.fileRangeOf(thisOptAR), roPerms, precommit)
							}
							return nil
						}
						return makeWritableError{
							file:     pma.file,
							required: pseg.fileRangeOf(thisReqAR),
							optional: pseg.fileRange(),
						}
					}
					return err
				}
				return nil
			}
			if optAR.Length() <= singleMapThreshold {
				if err := mapChunk(reqAR, optAR); err != nil {
					return err
				}
				if ctx.Killed() {
					return linuxerr.EINTR
				}
			} else {
				for windowStart := reqAR.Start &^ (singleMapThreshold - 1); ; {
					windowEnd := windowStart + singleMapThreshold
					if windowEnd < windowStart {
						windowEnd = optAR.End
					}
					windowAR := hostarch.AddrRange{windowStart, windowEnd}
					thisReqAR := reqAR.Intersect(windowAR)
					thisOptAR := optAR.Intersect(windowAR)
					if err := mapChunk(thisReqAR, thisOptAR); err != nil {
						return err
					}
					if ctx.Killed() {
						return linuxerr.EINTR
					}
					if windowEnd >= reqAR.End {
						break
					}
					windowStart = windowEnd
				}
			}
		}
		pseg = pseg.NextSegment()
	}
	return nil
}

// unmapASLocked removes all AddressSpace mappings for addresses in ar.
//
// +checklocksread:mm.activeMu
func (mm *MemoryManager) unmapASLocked(ar hostarch.AddrRange) {
	if ar.Length() == 0 {
		return
	}
	if mm.as == nil {
		// Being called from mm.DecUsers() after AddressSpace release.
		return
	}
	// unmapASLocked doesn't require vmas or pmas to exist for ar, so it can be
	// passed ranges that include addresses that can't be mapped by the
	// application.
	ar = ar.Intersect(mm.applicationAddrRange())
	mm.as.Unmap(ar.Start, uint64(ar.Length()))
}
