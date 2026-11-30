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

package memmap

import (
	"bytes"
	"fmt"
	"unsafe"
)

// FDRangeSeq represents a sequence of non-empty FDRanges.
//
// FDRangeSeqs are immutable and may be copied by value. The zero value of
// FDRangeSeq represents an empty sequence.
type FDRangeSeq struct {
	// If data == nil && limit == 0, then the FDRangeSeq is empty.
	// Invariants: sliceLenOrFD == 0; offset == 0.
	//
	// If data == nil && limit != 0, then the FDRangeSeq represents the single
	// non-empty FDRange{FD: sliceLenOrFD, FileRange: FileRange{offset, offset + limit}}.
	// Invariants: offset+limit does not overflow uint64.
	//
	// If data != nil, then sliceLenOrFD >= 2, and the FDRangeSeq represents
	// the `sliceLenOrFD` FDRanges in the array of FDRanges starting at address
	// `data`, starting at `offset` bytes into the first FDRange and limited to
	// the following `limit` bytes, skipping empty FDRanges.
	// Invariants: sliceLenOrFD >= 2; offset < data[0].Length(); limit > 0;
	// offset+limit <= the combined length of all FDRanges in the array; the
	// first FDRange in the array has non-zero length.
	data         unsafe.Pointer
	sliceLenOrFD int
	offset       uint64
	limit        uint64
}

// FDRangeSeqOf returns an FDRangeSeq representing the single FDRange fdr.
// If fdr has zero length, FDRangeSeqOf returns an empty FDRangeSeq.
//
// Preconditions: fdr.WellFormed().
func FDRangeSeqOf(fdr FDRange) FDRangeSeq {
	if !fdr.WellFormed() {
		panic(fmt.Sprintf("invalid FDRange: %v", fdr))
	}
	if fdr.Length() == 0 {
		return FDRangeSeq{}
	}
	return FDRangeSeq{
		sliceLenOrFD: fdr.FD,
		offset:       fdr.Start,
		limit:        fdr.Length(),
	}
}

// FDRangeSeqFromSlice returns an FDRangeSeq representing all non-empty
// FDRanges in slice. If slice contains FDRanges with zero length, FDRangeSeq
// will skip them during iteration.
//
// Whether the returned FDRangeSeq shares memory with slice is unspecified;
// clients should avoid mutating slices passed to FDRangeSeqFromSlice.
//
// Preconditions:
//   - All FDRanges in slice are well-formed.
//   - The combined length of all FDRanges in slice <= math.MaxUint64.
func FDRangeSeqFromSlice(slice []FDRange) FDRangeSeq {
	var limit uint64
	for _, fdr := range slice {
		if !fdr.WellFormed() {
			panic(fmt.Sprintf("invalid FDRange: %v", fdr))
		}
		sum := limit + fdr.Length()
		if sum < limit {
			panic("FDRangeSeq length overflows uint64")
		}
		limit = sum
	}
	return fdRangeSeqFromSliceLimited(skipEmptyFDRanges(slice), limit)
}

// Preconditions:
//   - All FDRanges in slice are well-formed.
//   - The combined length of all FDRanges in slice <= limit.
//   - If len(slice) != 0, the first FDRange in slice has non-zero length and
//     limit > 0.
func fdRangeSeqFromSliceLimited(slice []FDRange, limit uint64) FDRangeSeq {
	if len(slice) == 0 || limit == 0 {
		return FDRangeSeq{}
	}
	if len(slice) == 1 || limit <= slice[0].Length() {
		fdr := slice[0]
		if fdr.Length() > limit {
			fdr.End = fdr.Start + limit
		}
		return FDRangeSeqOf(fdr)
	}
	return FDRangeSeq{
		data:         unsafe.Pointer(&slice[0]),
		sliceLenOrFD: len(slice),
		limit:        limit,
	}
}

func skipEmptyFDRanges(slice []FDRange) []FDRange {
	for i, fdr := range slice {
		if fdr.Length() != 0 {
			return slice[i:]
		}
	}
	return nil
}

// IsEmpty returns true if s contains no FDRanges.
//
// Invariants: s.IsEmpty() == (s.NumRanges() == 0) == (s.NumBytes() == 0).
// (Of these, prefer to use s.IsEmpty().)
func (s FDRangeSeq) IsEmpty() bool {
	return s.limit == 0
}

// NumRanges returns the number of non-empty FDRanges in s.
func (s FDRangeSeq) NumRanges() int {
	var n int
	for !s.IsEmpty() {
		n++
		s = s.Tail()
	}
	return n
}

// NumBytes returns the sum of FDRange.Length() for all FDRanges in s.
func (s FDRangeSeq) NumBytes() uint64 {
	return s.limit
}

// Head returns the first FDRange in s.
//
// Preconditions: !s.IsEmpty().
func (s FDRangeSeq) Head() FDRange {
	if s.limit == 0 {
		panic("empty FDRangeSeq")
	}
	if s.data == nil {
		return FDRange{
			FD:        s.sliceLenOrFD,
			FileRange: FileRange{s.offset, s.offset + s.limit},
		}
	}
	fdr := *(*FDRange)(s.data)
	fdr.Start += s.offset
	if fdr.Length() > s.limit {
		fdr.End = fdr.Start + s.limit
	}
	return fdr
}

// Tail returns an FDRangeSeq consisting of all FDRanges in s after the first.
//
// Preconditions: !s.IsEmpty().
func (s FDRangeSeq) Tail() FDRangeSeq {
	if s.limit == 0 {
		panic("empty FDRangeSeq")
	}
	if s.data == nil {
		return FDRangeSeq{}
	}
	data := (*FDRange)(s.data)
	headLen := data.Length() - s.offset
	if headLen >= s.limit {
		return FDRangeSeq{}
	}
	extSlice := unsafe.Slice(data, s.sliceLenOrFD)
	tailSlice := skipEmptyFDRanges(extSlice[1:])
	return fdRangeSeqFromSliceLimited(tailSlice, s.limit-headLen)
}

// DropFirst returns an FDRangeSeq equivalent to s, but with the first n bytes
// omitted. If n >= s.NumBytes(), DropFirst returns an empty FDRangeSeq.
//
// Preconditions: n >= 0.
func (s FDRangeSeq) DropFirst(n int) FDRangeSeq {
	if n < 0 {
		panic(fmt.Sprintf("invalid n: %d", n))
	}
	return s.DropFirst64(uint64(n))
}

// DropFirst64 is equivalent to DropFirst but takes a uint64.
func (s FDRangeSeq) DropFirst64(n uint64) FDRangeSeq {
	if n >= s.limit {
		return FDRangeSeq{}
	}
	for {
		var headLen uint64
		if s.data == nil {
			headLen = s.limit
		} else {
			headLen = (*FDRange)(s.data).Length() - s.offset
		}
		if n < headLen {
			s.offset += n
			s.limit -= n
			return s
		}
		n -= headLen
		s = s.Tail()
	}
}

// TakeFirst returns an FDRangeSeq equivalent to the first n bytes of s. If n >
// s.NumBytes(), TakeFirst returns an FDRangeSeq equivalent to s.
//
// Preconditions: n >= 0.
func (s FDRangeSeq) TakeFirst(n int) FDRangeSeq {
	if n < 0 {
		panic(fmt.Sprintf("invalid n: %d", n))
	}
	return s.TakeFirst64(uint64(n))
}

// TakeFirst64 is equivalent to TakeFirst but takes a uint64.
func (s FDRangeSeq) TakeFirst64(n uint64) FDRangeSeq {
	if n == 0 {
		return FDRangeSeq{}
	}
	if s.limit > n {
		s.limit = n
	}
	return s
}

// String implements fmt.Stringer.String.
func (s FDRangeSeq) String() string {
	var buf bytes.Buffer
	buf.WriteByte('[')
	var sep string
	for !s.IsEmpty() {
		buf.WriteString(sep)
		sep = " "
		buf.WriteString(s.Head().String())
		s = s.Tail()
	}
	buf.WriteByte(']')
	return buf.String()
}
