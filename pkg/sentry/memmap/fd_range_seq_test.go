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
	"slices"
	"testing"
)

func TestFDRangeSeqOf(t *testing.T) {
	empty := FDRangeSeqOf(FDRange{FD: 3, FileRange: FileRange{0x1000, 0x1000}})
	if !empty.IsEmpty() {
		t.Fatalf("FDRangeSeqOf(empty).IsEmpty() = false, want true: %v", empty)
	}
	if empty.NumBytes() != 0 || empty.NumRanges() != 0 {
		t.Fatalf("FDRangeSeqOf(empty): bytes=%d ranges=%d, want 0, 0", empty.NumBytes(), empty.NumRanges())
	}

	for _, fd := range []int{-1, 0, 7} {
		want := FDRange{FD: fd, FileRange: FileRange{0x2000, 0x5000}}
		seq := FDRangeSeqOf(want)
		if seq.IsEmpty() {
			t.Fatalf("FDRangeSeqOf(%v).IsEmpty() = true, want false", want)
		}
		if got := seq.NumBytes(); got != 0x3000 {
			t.Fatalf("FDRangeSeqOf(%v).NumBytes() = %#x, want 0x3000", want, got)
		}
		if got := seq.NumRanges(); got != 1 {
			t.Fatalf("FDRangeSeqOf(%v).NumRanges() = %d, want 1", want, got)
		}
		if got := seq.Head(); got != want {
			t.Fatalf("FDRangeSeqOf(%v).Head() = %v, want %v", want, got, want)
		}
		if tail := seq.Tail(); !tail.IsEmpty() {
			t.Fatalf("FDRangeSeqOf(%v).Tail() = %v, want empty", want, tail)
		}
	}
}

type fdRangeSeqTest struct {
	desc       string
	ranges     []FDRange
	haveOffset bool
	offset     uint64
	haveLimit  bool
	limit      uint64
}

func (tc fdRangeSeqTest) wantRanges() []FDRange {
	offset := tc.offset
	limit := tc.limit
	var out []FDRange
	for _, fdr := range tc.ranges {
		if tc.haveOffset && offset > 0 {
			drop := min(offset, fdr.Length())
			fdr.Start += drop
			offset -= drop
		}
		if tc.haveLimit {
			take := min(limit, fdr.Length())
			fdr.End = fdr.Start + take
			limit -= take
		}
		if fdr.Length() != 0 {
			out = append(out, fdr)
		}
	}
	return out
}

func (tc fdRangeSeqTest) seq() FDRangeSeq {
	s := FDRangeSeqFromSlice(tc.ranges)
	if tc.haveOffset {
		s = s.DropFirst64(tc.offset)
	}
	if tc.haveLimit {
		s = s.TakeFirst64(tc.limit)
	}
	return s
}

var fdRangeSeqTests = []fdRangeSeqTest{
	{
		desc: "Empty sequence",
	},
	{
		desc: "Only empty FDRanges",
		ranges: []FDRange{
			{FD: 1, FileRange: FileRange{0x10, 0x10}},
			{FD: 2, FileRange: FileRange{0x20, 0x20}},
		},
	},
	{
		desc: "Sequence of length 1",
		ranges: []FDRange{
			{FD: 3, FileRange: FileRange{0x10, 0x16}},
		},
	},
	{
		desc: "Sequence of length 2",
		ranges: []FDRange{
			{FD: 3, FileRange: FileRange{0x10, 0x13}},
			{FD: 4, FileRange: FileRange{0x20, 0x23}},
		},
	},
	{
		desc: "Sequence with empty FDRanges interspersed",
		ranges: []FDRange{
			{FD: 1, FileRange: FileRange{0x0, 0x0}},
			{FD: 2, FileRange: FileRange{0x10, 0x13}},
			{FD: 3, FileRange: FileRange{0x20, 0x20}},
			{FD: 4, FileRange: FileRange{0x30, 0x30}},
			{FD: 5, FileRange: FileRange{0x40, 0x43}},
			{FD: 6, FileRange: FileRange{0x50, 0x50}},
		},
	},
	{
		desc: "Sequence with non-zero offset",
		ranges: []FDRange{
			{FD: 3, FileRange: FileRange{0x10, 0x13}},
			{FD: 4, FileRange: FileRange{0x20, 0x23}},
		},
		haveOffset: true,
		offset:     2,
	},
	{
		desc: "Sequence with non-maximal limit",
		ranges: []FDRange{
			{FD: 3, FileRange: FileRange{0x10, 0x13}},
			{FD: 4, FileRange: FileRange{0x20, 0x23}},
		},
		haveLimit: true,
		limit:     5,
	},
	{
		desc: "Sequence with limit inside first FDRange",
		ranges: []FDRange{
			{FD: 3, FileRange: FileRange{0x10, 0x14}},
			{FD: 4, FileRange: FileRange{0x20, 0x24}},
		},
		haveLimit: true,
		limit:     2,
	},
	{
		desc: "Sequence with offset and limit",
		ranges: []FDRange{
			{FD: 3, FileRange: FileRange{0x10, 0x13}},
			{FD: 4, FileRange: FileRange{0x20, 0x23}},
			{FD: 5, FileRange: FileRange{0x30, 0x33}},
		},
		haveOffset: true,
		offset:     2,
		haveLimit:  true,
		limit:      3,
	},
}

func TestFDRangeSeqTailIteration(t *testing.T) {
	for _, tc := range fdRangeSeqTests {
		t.Run(tc.desc, func(t *testing.T) {
			s := tc.seq()
			want := tc.wantRanges()
			var wantBytes uint64
			for _, fdr := range want {
				wantBytes += fdr.Length()
			}
			if got := s.NumBytes(); got != wantBytes {
				t.Fatalf("NumBytes() = %d, want %d", got, wantBytes)
			}
			if got := s.NumRanges(); got != len(want) {
				t.Fatalf("NumRanges() = %d, want %d", got, len(want))
			}

			var got []FDRange
			for !s.IsEmpty() {
				head := s.Head()
				got = append(got, head)
				next := s.Tail()
				if next.NumBytes() != s.NumBytes()-head.Length() {
					t.Fatalf("%v.Tail().NumBytes() = %d, want %d", s, next.NumBytes(), s.NumBytes()-head.Length())
				}
				s = next
			}
			if !slices.Equal(got, want) {
				t.Errorf("iterated FDRanges = %v, want %v", got, want)
			}
		})
	}
}

func TestFDRangeSeqDropSingleByteIteration(t *testing.T) {
	for _, tc := range fdRangeSeqTests {
		t.Run(tc.desc, func(t *testing.T) {
			s := tc.seq()
			want := tc.wantRanges()
			var wantSingleBytes []FDRange
			for _, fdr := range want {
				for off := fdr.Start; off < fdr.End; off++ {
					wantSingleBytes = append(wantSingleBytes, FDRange{
						FD:        fdr.FD,
						FileRange: FileRange{off, off + 1},
					})
				}
			}

			var gotSingleBytes []FDRange
			for !s.IsEmpty() {
				head := s.Head()
				gotSingleBytes = append(gotSingleBytes, FDRange{
					FD:        head.FD,
					FileRange: FileRange{head.Start, head.Start + 1},
				})
				next := s.DropFirst(1)
				if next.NumBytes() != s.NumBytes()-1 {
					t.Fatalf("%v.DropFirst(1).NumBytes() = %d, want %d", s, next.NumBytes(), s.NumBytes()-1)
				}
				s = next
			}
			if !slices.Equal(gotSingleBytes, wantSingleBytes) {
				t.Errorf("byte-by-byte iteration = %v, want %v", gotSingleBytes, wantSingleBytes)
			}
		})
	}
}

func TestFDRangeSeqDropBeyondLimit(t *testing.T) {
	s := FDRangeSeqFromSlice([]FDRange{
		{FD: 3, FileRange: FileRange{0x10, 0x13}},
		{FD: 4, FileRange: FileRange{0x20, 0x21}},
	})
	s = s.TakeFirst(1)
	if got := s.NumBytes(); got != 1 {
		t.Fatalf("TakeFirst(1).NumBytes() = %d, want 1", got)
	}
	s = s.DropFirst(2)
	if !s.IsEmpty() || s.NumBytes() != 0 {
		t.Fatalf("DropFirst(2) = %v (bytes=%d), want empty", s, s.NumBytes())
	}
}
