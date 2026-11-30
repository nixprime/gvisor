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
	"errors"
	"testing"

	"gvisor.dev/gvisor/pkg/hostarch"
)

type stubFile struct {
	File
}

func TestCheckTranslateResult(t *testing.T) {
	page := uint64(hostarch.PageSize)
	f := &stubFile{}
	req := MappableRange{Start: page, End: 3 * page}
	opt := MappableRange{Start: 0, End: 4 * page}
	testErr := errors.New("translate failed")

	for _, tc := range []struct {
		name    string
		ts      []Translation
		terr    error
		wantErr bool
	}{
		{
			name: "covers_required_nil_error",
			ts: []Translation{
				{Source: req, File: f, Offset: 0, Perms: hostarch.AnyAccess},
			},
			terr:    nil,
			wantErr: false,
		},
		{
			name: "covers_optional_nil_error",
			ts: []Translation{
				{Source: opt, File: f, Offset: 0, Perms: hostarch.AnyAccess},
			},
			terr:    nil,
			wantErr: false,
		},
		{
			name: "covers_required_non_nil_error",
			ts: []Translation{
				{Source: req, File: f, Offset: 0, Perms: hostarch.AnyAccess},
			},
			terr:    testErr,
			wantErr: true,
		},
		{
			name: "covers_optional_non_nil_error",
			ts: []Translation{
				{Source: opt, File: f, Offset: 0, Perms: hostarch.AnyAccess},
			},
			terr:    testErr,
			wantErr: true,
		},
		{
			name: "partial_required_non_nil_error",
			ts: []Translation{
				{Source: MappableRange{Start: page, End: 2 * page}, File: f, Offset: 0, Perms: hostarch.AnyAccess},
			},
			terr:    testErr,
			wantErr: false,
		},
		{
			name: "partial_required_nil_error",
			ts: []Translation{
				{Source: MappableRange{Start: page, End: 2 * page}, File: f, Offset: 0, Perms: hostarch.AnyAccess},
			},
			terr:    nil,
			wantErr: true,
		},
		{
			name:    "empty_translations_non_nil_error",
			ts:      nil,
			terr:    testErr,
			wantErr: false,
		},
		{
			name:    "empty_translations_nil_error",
			ts:      nil,
			terr:    nil,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckTranslateResult(req, opt, hostarch.Read, tc.ts, tc.terr)
			if (err != nil) != tc.wantErr {
				t.Errorf("CheckTranslateResult() = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestCheckDataFDsResult(t *testing.T) {
	page := uint64(hostarch.PageSize)
	req := FileRange{Start: page, End: 3 * page}
	opt := FileRange{Start: 0, End: 4 * page}
	testErr := errors.New("datafds failed")

	for _, tc := range []struct {
		name    string
		fdrs    FDRangeSeq
		ferr    error
		wantErr bool
	}{
		{
			name:    "covers_required_nil_error",
			fdrs:    FDRangeSeqOf(FDRange{FD: 3, FileRange: req}),
			ferr:    nil,
			wantErr: false,
		},
		{
			name:    "covers_optional_nil_error",
			fdrs:    FDRangeSeqOf(FDRange{FD: 3, FileRange: opt}),
			ferr:    nil,
			wantErr: false,
		},
		{
			name: "contiguous_multiple_covers_required_nil_error",
			fdrs: FDRangeSeqFromSlice([]FDRange{
				{FD: 3, FileRange: FileRange{Start: page, End: 2 * page}},
				{FD: 4, FileRange: FileRange{Start: 2 * page, End: 3 * page}},
			}),
			ferr:    nil,
			wantErr: false,
		},
		{
			name: "discontiguous_multiple",
			fdrs: FDRangeSeqFromSlice([]FDRange{
				{FD: 3, FileRange: FileRange{Start: 0, End: page}},
				{FD: 4, FileRange: FileRange{Start: 2 * page, End: 3 * page}},
			}),
			ferr:    nil,
			wantErr: true,
		},
		{
			name:    "negative_fd",
			fdrs:    FDRangeSeqOf(FDRange{FD: -1, FileRange: req}),
			ferr:    nil,
			wantErr: true,
		},
		{
			name:    "covers_required_non_nil_error",
			fdrs:    FDRangeSeqOf(FDRange{FD: 3, FileRange: req}),
			ferr:    testErr,
			wantErr: true,
		},
		{
			name:    "covers_optional_non_nil_error",
			fdrs:    FDRangeSeqOf(FDRange{FD: 3, FileRange: opt}),
			ferr:    testErr,
			wantErr: true,
		},
		{
			name:    "partial_required_non_nil_error",
			fdrs:    FDRangeSeqOf(FDRange{FD: 3, FileRange: FileRange{Start: page, End: 2 * page}}),
			ferr:    testErr,
			wantErr: false,
		},
		{
			name:    "partial_required_nil_error",
			fdrs:    FDRangeSeqOf(FDRange{FD: 3, FileRange: FileRange{Start: page, End: 2 * page}}),
			ferr:    nil,
			wantErr: true,
		},
		{
			name:    "empty_non_nil_error",
			fdrs:    FDRangeSeq{},
			ferr:    testErr,
			wantErr: false,
		},
		{
			name:    "empty_nil_error",
			fdrs:    FDRangeSeq{},
			ferr:    nil,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckDataFDsResult(req, opt, tc.fdrs, tc.ferr)
			if (err != nil) != tc.wantErr {
				t.Errorf("CheckDataFDsResult() = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}
