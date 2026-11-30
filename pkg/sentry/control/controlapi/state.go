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

package controlapi

import (
	"time"

	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/fscheckpoint"
	"gvisor.dev/gvisor/pkg/urpc"
)

// DefaultSaveRestoreExecTimeout is the default timeout for the save/restore
// binary.
const DefaultSaveRestoreExecTimeout = 10 * time.Minute

// SaveOpts contains the options of a checkpoint.
type SaveOpts struct {
	// Key is used to enable state integrity check.
	Key []byte `json:"key"`

	// Metadata is the set of metadata to prepend to the state file.
	Metadata map[string]string `json:"metadata"`

	// AppMFExcludeCommittedZeroPages indicates whether committed zero-filled
	// pages in the application memory file should be excluded from storage.
	AppMFExcludeCommittedZeroPages bool `json:"app_mf_exclude_committed_zero_pages"`

	// HavePagesFile indicates whether the pages metadata file (and, unless
	// ExcludePagesFile is true, the pages file) is provided.
	HavePagesFile bool `json:"have_pages_file"`

	// ExcludePagesFile indicates that MemoryFile page contents should not be
	// written to a pages file (pgalloc.PageStorageManual). Requires
	// HavePagesFile to be true so that MemoryFile metadata is written to the
	// pages metadata file.
	ExcludePagesFile bool `json:"exclude_pages_file,omitempty"`

	// NewUpperLayerResourceIDs lists the MemoryFile ResourceIDs corresponding to
	// new empty upper-layer backing files appended at the end of FilePayload
	// when Resume && ExcludePagesFile.
	NewUpperLayerResourceIDs []checkpoint.ResourceID `json:"new_upper_layer_resource_ids,omitempty"`

	// FilePayload contains the following:
	// 1. checkpoint state file.
	// 2. optional checkpoint pages metadata file (if HavePagesFile is true).
	// 3. optional checkpoint pages file (if HavePagesFile && !ExcludePagesFile).
	// 4. 4 files (manifest, multi-tar, pages metadata, pages) per bundle in
	//    SplitFSCheckpointPaths, in bundle order.
	// 5. 1 new upper layer file per entry in NewUpperLayerResourceIDs.
	urpc.FilePayload

	// Resume indicates if the sandbox process should continue running
	// after checkpointing.
	Resume bool

	// ExecOpts contains options for executing a binary during save/restore.
	ExecOpts SaveRestoreExecOpts

	// If UseCheckpointGofer is true, the first and only file in FilePayload is
	// a Unix domain socket connected to a URPC server implementing
	// stateipc.AsyncFileServer and providing checkpoint files.
	UseCheckpointGofer bool `json:"use_checkpoint_gofer"`

	// CudaCheckpointPath is the path to the cuda-checkpoint binary.
	CudaCheckpointPath string `json:"cuda_checkpoint_path"`

	// CudaCheckpointSequential indicates whether cuda-checkpoint should be run
	// sequentially (rather than in parallel).
	CudaCheckpointSequential bool `json:"cuda_checkpoint_sequential"`

	// SplitFSCheckpointPaths lists the filesystem checkpoint bundles to save in
	// separate files. Filesystems not in any bundle are saved in the regular
	// checkpoint files. Use the path "all-tmpfs" to include all tmpfs mounts.
	SplitFSCheckpointPaths []fscheckpoint.Bundle `json:"split_fs_checkpoint_paths"`

	// RunscVersion is the runsc binary version.
	RunscVersion string `json:"runsc_version"`

	// ValidateMetadata indicates whether filesystem implementations backed by
	// remote filesystems should refresh metadata during save so that restore
	// can validate file sizes and/or modification timestamps.
	ValidateMetadata bool `json:"validate_metadata"`

	// GraphEngine, when non-nil, overrides the process-wide state engine used
	// for this checkpoint operation. When nil, the sandbox's configured state
	// engine is used.
	GraphEngine *bool `json:"graph_engine,omitempty"`
}

// SaveRestoreExecOpts contains options for executing a binary
// during save/restore.
type SaveRestoreExecOpts struct {
	// Argv is the argv of the save/restore binary split by spaces.
	// The first element is the path to the binary.
	Argv string

	// Timeout is the timeout for waiting for the save/restore binary.
	Timeout time.Duration

	// ContainerID is the ID of the container that the save/restore binary executes in.
	ContainerID string
}

// SavedMemoryFileLayers records the ordered layer IDs saved for a single
// MemoryFile.
type SavedMemoryFileLayers struct {
	ResourceID checkpoint.ResourceID `json:"resource_id"`
	LayerIDs   []string              `json:"layer_ids"`
}

// SaveReply is the reply to a checkpoint request.
type SaveReply struct {
	SavedLayers []SavedMemoryFileLayers `json:"saved_layers,omitempty"`
}
