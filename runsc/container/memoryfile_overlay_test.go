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

package container

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/state/checkpointfiles"
	"gvisor.dev/gvisor/pkg/state/statefile"
	"gvisor.dev/gvisor/pkg/test/testutil"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/sandbox"
)

const memOverlaySocketPath = "/scratch/memoverlay.sock"

// mountTestTmpfs creates a temporary directory backed by tmpfs so upper-layer
// MemoryFile backing files live on tmpfs without triggering non-tmpfs warnings.
func mountTestTmpfs(tb testing.TB, pattern string) string {
	tb.Helper()
	dir, err := os.MkdirTemp(testutil.TmpDir(), pattern)
	if err != nil {
		tb.Fatalf("os.MkdirTemp failed: %v", err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		os.RemoveAll(dir)
		tb.Fatalf("os.Chmod(%q) failed: %v", dir, err)
	}
	mounted := unix.Mount("tmpfs", dir, "tmpfs", 0, "mode=0777") == nil
	tb.Cleanup(func() {
		if mounted {
			_ = unix.Unmount(dir, unix.MNT_DETACH)
		}
		_ = os.RemoveAll(dir)
	})
	return dir
}

// makeHostTestDir creates a directory directly on testutil.TmpDir() (without a
// nested mount) so it is visible through NewSpecWithArgs's non-recursive bind
// mount of testutil.TmpDir().
func makeHostTestDir(tb testing.TB, pattern string) string {
	tb.Helper()
	dir, err := os.MkdirTemp(testutil.TmpDir(), pattern)
	if err != nil {
		tb.Fatalf("os.MkdirTemp failed: %v", err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		os.RemoveAll(dir)
		tb.Fatalf("os.Chmod(%q) failed: %v", dir, err)
	}
	tb.Cleanup(func() {
		_ = os.RemoveAll(dir)
	})
	return dir
}

func makeCheckpointDir(tb testing.TB, parent, name string) string {
	tb.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0777); err != nil {
		tb.Fatalf("os.MkdirAll(%q) failed: %v", dir, err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		tb.Fatalf("os.Chmod(%q) failed: %v", dir, err)
	}
	return dir
}

func allocatedFileBytes(tb testing.TB, path string) int64 {
	tb.Helper()
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		tb.Fatalf("unix.Stat(%q) failed: %v", path, err)
	}
	return st.Blocks * 512
}

// sandboxHasOpenFile reports whether the host process pid holds an open file
// descriptor referring to the same (device, inode) as targetPath.
func sandboxHasOpenFile(tb testing.TB, pid int, targetPath string) bool {
	tb.Helper()
	var want unix.Stat_t
	if err := unix.Stat(targetPath, &want); err != nil {
		tb.Fatalf("unix.Stat(%q) failed: %v", targetPath, err)
	}
	fdDir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		tb.Fatalf("os.ReadDir(%q) failed: %v", fdDir, err)
	}
	for _, entry := range entries {
		var got unix.Stat_t
		if err := unix.Stat(filepath.Join(fdDir, entry.Name()), &got); err == nil {
			if got.Dev == want.Dev && got.Ino == want.Ino {
				return true
			}
		}
	}
	return false
}

func newMemoryOverlaySpec(tb testing.TB, app string, pages int, readyFile string, withOverlayFile bool) *specs.Spec {
	tb.Helper()
	argv := []string{
		app,
		"memory-overlay",
		fmt.Sprintf("--pages=%d", pages),
		"--socket=" + memOverlaySocketPath,
		"--tmpfs-file=/scratch/tmpfs.dat",
	}
	if readyFile != "" {
		argv = append(argv, "--ready-file="+readyFile)
	}
	if withOverlayFile {
		argv = append(argv, "--overlay-file=/memoverlay-rootfs.dat")
	}
	spec := testutil.NewSpecWithArgs(argv...)
	spec.Root.Readonly = !withOverlayFile
	spec.Mounts = append(spec.Mounts, specs.Mount{
		Destination: "/scratch",
		Type:        "tmpfs",
	})
	return spec
}

func runMemoryOverlayCmd(tb testing.TB, conf *config.Config, cont *Container, app, cmd string) {
	tb.Helper()
	out, err := executeCombinedOutput(conf, cont, nil, app, "memory-overlay", "--client", "--socket="+memOverlaySocketPath, "--cmd="+cmd)
	if err != nil {
		tb.Fatalf("memory-overlay command %q failed: %v\noutput: %s", cmd, err, out)
	}
}

func verifyManualCheckpointFiles(t *testing.T, ckptDir string) []sandbox.MemoryFileLayer {
	t.Helper()
	if _, err := os.Stat(filepath.Join(ckptDir, checkpointfiles.StateFileName)); err != nil {
		t.Fatalf("missing %s: %v", checkpointfiles.StateFileName, err)
	}
	if _, err := os.Stat(filepath.Join(ckptDir, checkpointfiles.PagesMetadataFileName)); err != nil {
		t.Fatalf("missing %s: %v", checkpointfiles.PagesMetadataFileName, err)
	}
	if _, err := os.Stat(filepath.Join(ckptDir, checkpointfiles.PagesFileName)); !os.IsNotExist(err) {
		t.Fatalf("expected no %s for PageStorageManual checkpoint, got stat err=%v", checkpointfiles.PagesFileName, err)
	}
	layers, err := sandbox.ReadLayersFile(filepath.Join(ckptDir, checkpointfiles.LayersFileName))
	if err != nil {
		t.Fatalf("ReadLayersFile(%q) failed: %v", ckptDir, err)
	}
	if len(layers) == 0 {
		t.Fatalf("ReadLayersFile(%q) returned empty layer list", ckptDir)
	}
	return layers
}

// TestMemoryFileOverlaySuspendResume tests checkpointing a sandbox with
// PageStorageManual and exiting, then restoring with ReuseUpperLayer = true.
func TestMemoryFileOverlaySuspendResume(t *testing.T) {
	app, err := testutil.FindFile("test/cmd/test_app/test_app")
	if err != nil {
		t.Fatalf("FindFile(test_app): %v", err)
	}

	for name, baseConf := range configs(t, true /* noOverlay */) {
		for _, keepFilestore := range []bool{false, true} {
			subName := name
			if keepFilestore {
				subName += "/keep-filestore"
			}
			t.Run(subName, func(t *testing.T) {
				workDir := mountTestTmpfs(t, "memoverlay-suspend-resume")
				hostDir := makeHostTestDir(t, "memoverlay-suspend-host")
				memDir := makeCheckpointDir(t, workDir, "mem")
				ckptDir := makeCheckpointDir(t, hostDir, "ckpt")
				readyPath := filepath.Join(hostDir, "ready")

				conf := *baseConf
				conf.AppMemoryFileDir = memDir
				if keepFilestore {
					filestoreDir := makeCheckpointDir(t, workDir, "filestore")
					if err := conf.Overlay2.Set("root:dir=" + filestoreDir + ",keep-filestore"); err != nil {
						t.Fatalf("Overlay2.Set: %v", err)
					}
				}

				const numPages = 2048 // 8 MiB at 4 KiB pages.
				spec := newMemoryOverlaySpec(t, app, numPages, readyPath, keepFilestore)
				_, bundleDir, cleanupBundle, err := testutil.SetupContainer(spec, &conf)
				if err != nil {
					t.Fatalf("SetupContainer: %v", err)
				}
				defer cleanupBundle()

				cont1, err := New(&conf, Args{
					ID:        testutil.RandomContainerID(),
					Spec:      spec,
					BundleDir: bundleDir,
				})
				if err != nil {
					t.Fatalf("New(cont1): %v", err)
				}
				defer func() {
					if cont1 != nil {
						cont1.Destroy()
					}
				}()
				if err := cont1.Start(&conf); err != nil {
					t.Fatalf("Start(cont1): %v", err)
				}
				if err := testutil.Poll(func() error {
					_, err := os.Stat(readyPath)
					return err
				}, 30*time.Second); err != nil {
					t.Fatalf("waiting for workload ready: %v", err)
				}

				if err := cont1.Checkpoint(&conf, ckptDir, sandbox.CheckpointOpts{
					Compression:      statefile.CompressionLevelNone,
					ExcludePagesFile: true,
					Resume:           false,
				}); err != nil {
					t.Fatalf("Checkpoint(cont1): %v", err)
				}
				if err := cont1.Destroy(); err != nil {
					t.Fatalf("Destroy(cont1): %v", err)
				}
				cont1 = nil

				layers := verifyManualCheckpointFiles(t, ckptDir)
				mainMemPath := filepath.Join(memDir, sentryapi.AppMemoryFileName)
				minExpectedBytes := int64(numPages * unix.Getpagesize())
				if got := allocatedFileBytes(t, mainMemPath); got < minExpectedBytes {
					t.Fatalf("main.mem allocated bytes = %d, want >= %d", got, minExpectedBytes)
				}
				if keepFilestore && len(layers) < 2 {
					t.Fatalf("expected main and filestore layers in %s, got %+v", checkpointfiles.LayersFileName, layers)
				}

				cont2, err := New(&conf, Args{
					ID:                testutil.RandomContainerID(),
					Spec:              spec,
					BundleDir:         bundleDir,
					CheckpointDirPath: ckptDir,
				})
				if err != nil {
					t.Fatalf("New(cont2): %v", err)
				}
				defer cont2.Destroy()

				if err := cont2.RestoreWithOpts(&conf, sandbox.RestoreOpts{
					ImagePath:       ckptDir,
					DirectIO:        sandbox.DirectIOOff,
					ReuseUpperLayer: true,
				}); err != nil {
					t.Fatalf("RestoreWithOpts(cont2, ReuseUpperLayer=true): %v", err)
				}

				if _, err := os.Stat(mainMemPath + ".1"); !os.IsNotExist(err) {
					t.Fatalf("expected ReuseUpperLayer=true not to create %s.1, stat err=%v", mainMemPath, err)
				}
				if !sandboxHasOpenFile(t, cont2.SandboxPid(), mainMemPath) {
					t.Fatalf("restored sandbox PID %d does not have reused upper layer %q open", cont2.SandboxPid(), mainMemPath)
				}

				runMemoryOverlayCmd(t, &conf, cont2, app, "VERIFY 0 0 init")
				runMemoryOverlayCmd(t, &conf, cont2, app, "MUTATE 16 0 resumed")
				runMemoryOverlayCmd(t, &conf, cont2, app, "VERIFY 16 0 resumed")
				runMemoryOverlayCmd(t, &conf, cont2, app, "QUIT")

				ws, err := cont2.Wait()
				if err != nil {
					t.Fatalf("Wait(cont2): %v", err)
				}
				if ws.ExitStatus() != 0 {
					t.Fatalf("cont2 exited with status %v (exit=%d), want 0", ws, ws.ExitStatus())
				}
			})
		}
	}
}

// TestMemoryFileOverlayPseudoFork tests checkpointing a sandbox with
// PageStorageManual and resuming, then restoring two sandboxes with
// ReuseUpperLayer = false so all three sandboxes share the lower layer file
// and its memory.
func TestMemoryFileOverlayPseudoFork(t *testing.T) {
	app, err := testutil.FindFile("test/cmd/test_app/test_app")
	if err != nil {
		t.Fatalf("FindFile(test_app): %v", err)
	}

	for name, baseConf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			workDir := mountTestTmpfs(t, "memoverlay-pseudofork")
			hostDir := makeHostTestDir(t, "memoverlay-pseudofork-host")
			memDir1 := makeCheckpointDir(t, workDir, "mem1")
			memDir2 := makeCheckpointDir(t, workDir, "mem2")
			memDir3 := makeCheckpointDir(t, workDir, "mem3")
			ckptDir := makeCheckpointDir(t, hostDir, "ckpt")
			readyPath := filepath.Join(hostDir, "ready")

			conf1 := *baseConf
			conf1.AppMemoryFileDir = memDir1
			conf1.AppMemoryAccounting = config.AppMemoryAccountingAllocated

			const numPages = 4096 // 16 MiB at 4 KiB pages.
			spec := newMemoryOverlaySpec(t, app, numPages, readyPath, false /* withOverlayFile */)
			_, bundleDir, cleanupBundle, err := testutil.SetupContainer(spec, &conf1)
			if err != nil {
				t.Fatalf("SetupContainer: %v", err)
			}
			defer cleanupBundle()

			cont1, err := New(&conf1, Args{
				ID:        testutil.RandomContainerID(),
				Spec:      spec,
				BundleDir: bundleDir,
			})
			if err != nil {
				t.Fatalf("New(cont1): %v", err)
			}
			defer cont1.Destroy()
			if err := cont1.Start(&conf1); err != nil {
				t.Fatalf("Start(cont1): %v", err)
			}
			if err := testutil.Poll(func() error {
				_, err := os.Stat(readyPath)
				return err
			}, 30*time.Second); err != nil {
				t.Fatalf("waiting for workload ready: %v", err)
			}

			// Checkpoint cont1 and resume: pushes a new upper layer (main.mem.1)
			// in cont1 while freezing main.mem as the shared lower layer.
			if err := cont1.Checkpoint(&conf1, ckptDir, sandbox.CheckpointOpts{
				Compression:      statefile.CompressionLevelNone,
				ExcludePagesFile: true,
				Resume:           true,
			}); err != nil {
				t.Fatalf("Checkpoint(cont1, Resume=true): %v", err)
			}

			layers := verifyManualCheckpointFiles(t, ckptDir)
			sharedLowerPath := filepath.Join(memDir1, sentryapi.AppMemoryFileName)
			upper1Path := sharedLowerPath + ".1"
			if len(layers) != 1 || layers[0].ResourceID != (checkpoint.ResourceID{}) || layers[0].Path != sharedLowerPath {
				t.Fatalf("unexpected layers in %s: got %+v, want single layer at %q", checkpointfiles.LayersFileName, layers, sharedLowerPath)
			}
			if _, err := os.Stat(upper1Path); err != nil {
				t.Fatalf("expected resumed sandbox to push new upper layer %q: %v", upper1Path, err)
			}

			// Restore two additional sandboxes with ReuseUpperLayer = false.
			restoreClone := func(memDir string) (*config.Config, *Container) {
				cloneConf := conf1
				cloneConf.AppMemoryFileDir = memDir
				c, err := New(&cloneConf, Args{
					ID:                testutil.RandomContainerID(),
					Spec:              spec,
					BundleDir:         bundleDir,
					CheckpointDirPath: ckptDir,
				})
				if err != nil {
					t.Fatalf("New(clone in %q): %v", memDir, err)
				}
				if err := c.RestoreWithOpts(&cloneConf, sandbox.RestoreOpts{
					ImagePath:       ckptDir,
					DirectIO:        sandbox.DirectIOOff,
					ReuseUpperLayer: false,
				}); err != nil {
					c.Destroy()
					t.Fatalf("RestoreWithOpts(clone in %q, ReuseUpperLayer=false): %v", memDir, err)
				}
				return &cloneConf, c
			}
			conf2, cont2 := restoreClone(memDir2)
			defer cont2.Destroy()
			conf3, cont3 := restoreClone(memDir3)
			defer cont3.Destroy()

			upper2Path := filepath.Join(memDir2, sentryapi.AppMemoryFileName)
			upper3Path := filepath.Join(memDir3, sentryapi.AppMemoryFileName)

			// Verify all three sandboxes hold open FDs to the shared lower layer
			// and can read the full pre-checkpoint working set without copying up.
			for idx, item := range []struct {
				conf *config.Config
				cont *Container
			}{
				{&conf1, cont1},
				{conf2, cont2},
				{conf3, cont3},
			} {
				if !sandboxHasOpenFile(t, item.cont.SandboxPid(), sharedLowerPath) {
					t.Fatalf("sandbox %d (PID %d) does not have shared lower layer %q open", idx+1, item.cont.SandboxPid(), sharedLowerPath)
				}
				runMemoryOverlayCmd(t, item.conf, item.cont, app, "VERIFY 0 0 init")
			}

			lowerBytes := allocatedFileBytes(t, sharedLowerPath)
			minExpectedLower := int64(numPages * unix.Getpagesize())
			if lowerBytes < minExpectedLower {
				t.Fatalf("shared lower layer allocated bytes = %d, want >= %d", lowerBytes, minExpectedLower)
			}
			for _, up := range []string{upper1Path, upper2Path, upper3Path} {
				if upBytes := allocatedFileBytes(t, up); upBytes >= lowerBytes/2 {
					t.Fatalf("upper layer %q allocated %d bytes before workload mutation (shared lower=%d bytes); expected pages to remain shared in lower layer", up, upBytes, lowerBytes)
				}
			}

			// Mutate distinct pages in each sandbox and verify isolated copy-up.
			runMemoryOverlayCmd(t, &conf1, cont1, app, "MUTATE 64 1 fork1")
			runMemoryOverlayCmd(t, conf2, cont2, app, "MUTATE 64 2 fork2")
			runMemoryOverlayCmd(t, conf3, cont3, app, "MUTATE 64 3 fork3")

			runMemoryOverlayCmd(t, &conf1, cont1, app, "VERIFY 64 1 fork1")
			runMemoryOverlayCmd(t, conf2, cont2, app, "VERIFY 64 2 fork2")
			runMemoryOverlayCmd(t, conf3, cont3, app, "VERIFY 64 3 fork3")

			for _, item := range []struct {
				conf *config.Config
				cont *Container
			}{
				{&conf1, cont1},
				{conf2, cont2},
				{conf3, cont3},
			} {
				runMemoryOverlayCmd(t, item.conf, item.cont, app, "QUIT")
				ws, err := item.cont.Wait()
				if err != nil {
					t.Fatalf("Wait(%s): %v", item.cont.ID, err)
				}
				if ws.ExitStatus() != 0 {
					t.Fatalf("container %s exited with %v, want 0", item.cont.ID, ws)
				}
			}
		})
	}
}

// TestMemoryFileOverlayIncrementalSnapshots tests checkpointing a sandbox with
// PageStorageManual and exiting, restoring two sandboxes with
// ReuseUpperLayer = false sharing the lower layer file and memory, and taking
// a second incremental snapshot from one of the restored sandboxes.
func TestMemoryFileOverlayIncrementalSnapshots(t *testing.T) {
	app, err := testutil.FindFile("test/cmd/test_app/test_app")
	if err != nil {
		t.Fatalf("FindFile(test_app): %v", err)
	}

	for name, baseConf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			workDir := mountTestTmpfs(t, "memoverlay-incremental")
			hostDir := makeHostTestDir(t, "memoverlay-incremental-host")
			memDir1 := makeCheckpointDir(t, workDir, "mem1")
			memDir2 := makeCheckpointDir(t, workDir, "mem2")
			memDir3 := makeCheckpointDir(t, workDir, "mem3")
			memDir4 := makeCheckpointDir(t, workDir, "mem4")
			ckpt1Dir := makeCheckpointDir(t, hostDir, "ckpt1")
			ckpt2Dir := makeCheckpointDir(t, hostDir, "ckpt2")
			readyPath := filepath.Join(hostDir, "ready")

			conf1 := *baseConf
			conf1.AppMemoryFileDir = memDir1
			conf1.AppMemoryAccounting = config.AppMemoryAccountingAllocated

			const numPages = 4096 // 16 MiB at 4 KiB pages.
			spec := newMemoryOverlaySpec(t, app, numPages, readyPath, false /* withOverlayFile */)
			_, bundleDir, cleanupBundle, err := testutil.SetupContainer(spec, &conf1)
			if err != nil {
				t.Fatalf("SetupContainer: %v", err)
			}
			defer cleanupBundle()

			cont1, err := New(&conf1, Args{
				ID:        testutil.RandomContainerID(),
				Spec:      spec,
				BundleDir: bundleDir,
			})
			if err != nil {
				t.Fatalf("New(cont1): %v", err)
			}
			defer func() {
				if cont1 != nil {
					cont1.Destroy()
				}
			}()
			if err := cont1.Start(&conf1); err != nil {
				t.Fatalf("Start(cont1): %v", err)
			}
			if err := testutil.Poll(func() error {
				_, err := os.Stat(readyPath)
				return err
			}, 30*time.Second); err != nil {
				t.Fatalf("waiting for workload ready: %v", err)
			}

			// Checkpoint cont1 and exit.
			if err := cont1.Checkpoint(&conf1, ckpt1Dir, sandbox.CheckpointOpts{
				Compression:      statefile.CompressionLevelNone,
				ExcludePagesFile: true,
				Resume:           false,
			}); err != nil {
				t.Fatalf("Checkpoint(cont1): %v", err)
			}
			if err := cont1.Destroy(); err != nil {
				t.Fatalf("Destroy(cont1): %v", err)
			}
			cont1 = nil

			layers1 := verifyManualCheckpointFiles(t, ckpt1Dir)
			sharedBasePath := filepath.Join(memDir1, sentryapi.AppMemoryFileName)
			if len(layers1) != 1 || layers1[0].Path != sharedBasePath {
				t.Fatalf("unexpected ckpt1 layers: got %+v, want single layer at %q", layers1, sharedBasePath)
			}

			restoreFrom := func(ckptDir, memDir string) (*config.Config, *Container) {
				cloneConf := conf1
				cloneConf.AppMemoryFileDir = memDir
				c, err := New(&cloneConf, Args{
					ID:                testutil.RandomContainerID(),
					Spec:              spec,
					BundleDir:         bundleDir,
					CheckpointDirPath: ckptDir,
				})
				if err != nil {
					t.Fatalf("New(restore in %q): %v", memDir, err)
				}
				if err := c.RestoreWithOpts(&cloneConf, sandbox.RestoreOpts{
					ImagePath:       ckptDir,
					DirectIO:        sandbox.DirectIOOff,
					ReuseUpperLayer: false,
				}); err != nil {
					c.Destroy()
					t.Fatalf("RestoreWithOpts(in %q, ReuseUpperLayer=false): %v", memDir, err)
				}
				return &cloneConf, c
			}

			conf2, cont2 := restoreFrom(ckpt1Dir, memDir2)
			defer func() {
				if cont2 != nil {
					cont2.Destroy()
				}
			}()
			conf3, cont3 := restoreFrom(ckpt1Dir, memDir3)
			defer cont3.Destroy()

			upper2Path := filepath.Join(memDir2, sentryapi.AppMemoryFileName)
			upper3Path := filepath.Join(memDir3, sentryapi.AppMemoryFileName)

			// Both restored sandboxes must map the shared base layer and share its memory.
			for idx, item := range []struct {
				conf *config.Config
				cont *Container
			}{
				{conf2, cont2},
				{conf3, cont3},
			} {
				if !sandboxHasOpenFile(t, item.cont.SandboxPid(), sharedBasePath) {
					t.Fatalf("restored sandbox %d (PID %d) does not have shared lower layer %q open", idx+2, item.cont.SandboxPid(), sharedBasePath)
				}
				runMemoryOverlayCmd(t, item.conf, item.cont, app, "VERIFY 0 0 init")
			}

			baseBytes := allocatedFileBytes(t, sharedBasePath)
			minExpectedBase := int64(numPages * unix.Getpagesize())
			if baseBytes < minExpectedBase {
				t.Fatalf("shared base layer allocated bytes = %d, want >= %d", baseBytes, minExpectedBase)
			}
			for _, up := range []string{upper2Path, upper3Path} {
				if upBytes := allocatedFileBytes(t, up); upBytes >= baseBytes/2 {
					t.Fatalf("upper layer %q allocated %d bytes before mutation (shared base=%d bytes)", up, upBytes, baseBytes)
				}
			}

			// Mutate sparse subsets independently in cont2 and cont3.
			runMemoryOverlayCmd(t, conf2, cont2, app, "MUTATE 128 1 snap2")
			runMemoryOverlayCmd(t, conf3, cont3, app, "MUTATE 128 2 snap3")
			runMemoryOverlayCmd(t, conf2, cont2, app, "VERIFY 128 1 snap2")
			runMemoryOverlayCmd(t, conf3, cont3, app, "VERIFY 128 2 snap3")

			// Take an incremental second snapshot from cont2 and exit cont2.
			if err := cont2.Checkpoint(conf2, ckpt2Dir, sandbox.CheckpointOpts{
				Compression:      statefile.CompressionLevelNone,
				ExcludePagesFile: true,
				Resume:           false,
			}); err != nil {
				t.Fatalf("Checkpoint(cont2 -> ckpt2): %v", err)
			}
			if err := cont2.Destroy(); err != nil {
				t.Fatalf("Destroy(cont2): %v", err)
			}
			cont2 = nil

			layers2 := verifyManualCheckpointFiles(t, ckpt2Dir)
			if len(layers2) != 2 || layers2[0].Path != sharedBasePath || layers2[1].Path != upper2Path {
				t.Fatalf("unexpected ckpt2 layers: got %+v, want [%q, %q]", layers2, sharedBasePath, upper2Path)
			}
			if deltaBytes := allocatedFileBytes(t, upper2Path); deltaBytes >= baseBytes/2 {
				t.Fatalf("incremental layer %q allocated %d bytes, expected < %d (half of base layer)", upper2Path, deltaBytes, baseBytes/2)
			}

			// Restore cont4 from the two-layer incremental snapshot while cont3 is still running.
			conf4, cont4 := restoreFrom(ckpt2Dir, memDir4)
			defer cont4.Destroy()
			if !sandboxHasOpenFile(t, cont4.SandboxPid(), sharedBasePath) {
				t.Fatalf("cont4 does not have base layer %q open", sharedBasePath)
			}
			if !sandboxHasOpenFile(t, cont4.SandboxPid(), upper2Path) {
				t.Fatalf("cont4 does not have incremental layer %q open", upper2Path)
			}

			runMemoryOverlayCmd(t, conf4, cont4, app, "VERIFY 128 1 snap2")
			runMemoryOverlayCmd(t, conf3, cont3, app, "VERIFY 128 2 snap3")

			for _, item := range []struct {
				conf *config.Config
				cont *Container
			}{
				{conf3, cont3},
				{conf4, cont4},
			} {
				runMemoryOverlayCmd(t, item.conf, item.cont, app, "QUIT")
				ws, err := item.cont.Wait()
				if err != nil {
					t.Fatalf("Wait(%s): %v", item.cont.ID, err)
				}
				if ws.ExitStatus() != 0 {
					t.Fatalf("container %s exited with %v, want 0", item.cont.ID, ws)
				}
			}
		})
	}
}

// TestMemoryFileOverlayRejectsCommittedAccounting verifies that creating
// non-empty MemoryFile lower layers (via --exclude-pages-file --leave-running
// or restoring with ReuseUpperLayer=false) fails cleanly when
// --app-memory-accounting=committed is in effect.
func TestMemoryFileOverlayRejectsCommittedAccounting(t *testing.T) {
	app, err := testutil.FindFile("test/cmd/test_app/test_app")
	if err != nil {
		t.Fatal("error finding test_app:", err)
	}

	for name, baseConf := range configs(t, true /* noOverlay */) {
		t.Run(name, func(t *testing.T) {
			workDir := mountTestTmpfs(t, "memoverlay-committed-reject")
			hostDir := makeHostTestDir(t, "memoverlay-committed-reject-host")
			memDir1 := makeCheckpointDir(t, workDir, "mem1")
			memDir2 := makeCheckpointDir(t, workDir, "mem2")
			ckptLeaveDir := makeCheckpointDir(t, hostDir, "ckpt-leave")
			ckptExitDir := makeCheckpointDir(t, hostDir, "ckpt-exit")
			readyPath := filepath.Join(hostDir, "ready")

			conf := *baseConf
			conf.AppMemoryFileDir = memDir1
			conf.AppMemoryAccounting = config.AppMemoryAccountingCommitted

			spec := newMemoryOverlaySpec(t, app, 256, readyPath, false /* withOverlayFile */)
			_, bundleDir, cleanupBundle, err := testutil.SetupContainer(spec, &conf)
			if err != nil {
				t.Fatalf("SetupContainer: %v", err)
			}
			defer cleanupBundle()

			cont, err := New(&conf, Args{
				ID:        testutil.RandomContainerID(),
				Spec:      spec,
				BundleDir: bundleDir,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() {
				if cont != nil {
					cont.Destroy()
				}
			}()
			if err := cont.Start(&conf); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if err := testutil.Poll(func() error {
				_, err := os.Stat(readyPath)
				return err
			}, 30*time.Second); err != nil {
				t.Fatalf("waiting for workload ready: %v", err)
			}

			// --exclude-pages-file --leave-running requires pushing a new upper
			// layer, which must fail under AppMemoryAccountingCommitted while
			// leaving the running container intact.
			if err := cont.Checkpoint(&conf, ckptLeaveDir, sandbox.CheckpointOpts{
				Compression:      statefile.CompressionLevelNone,
				ExcludePagesFile: true,
				Resume:           true,
			}); err == nil {
				t.Fatal("Checkpoint(--exclude-pages-file --leave-running) succeeded under AppMemoryAccountingCommitted, want error")
			}
			runMemoryOverlayCmd(t, &conf, cont, app, "VERIFY 0 0 init")

			// --exclude-pages-file without --leave-running exits without
			// pushing a lower layer, so it succeeds; restoring with
			// ReuseUpperLayer=false under AppMemoryAccountingCommitted must fail.
			if err := cont.Checkpoint(&conf, ckptExitDir, sandbox.CheckpointOpts{
				Compression:      statefile.CompressionLevelNone,
				ExcludePagesFile: true,
				Resume:           false,
			}); err != nil {
				t.Fatalf("Checkpoint(--exclude-pages-file): %v", err)
			}
			if err := cont.Destroy(); err != nil {
				t.Fatalf("Destroy: %v", err)
			}
			cont = nil

			restoreConf := conf
			restoreConf.AppMemoryFileDir = memDir2
			restored, err := New(&restoreConf, Args{
				ID:                testutil.RandomContainerID(),
				Spec:              spec,
				BundleDir:         bundleDir,
				CheckpointDirPath: ckptExitDir,
			})
			if err != nil {
				t.Fatalf("New(restore): %v", err)
			}
			defer restored.Destroy()
			if err := restored.RestoreWithOpts(&restoreConf, sandbox.RestoreOpts{
				ImagePath:       ckptExitDir,
				DirectIO:        sandbox.DirectIOOff,
				ReuseUpperLayer: false,
			}); err == nil {
				t.Fatal("RestoreWithOpts(ReuseUpperLayer=false) succeeded under AppMemoryAccountingCommitted, want error")
			}
		})
	}
}
