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
	"gvisor.dev/gvisor/pkg/state/statefile"
	"gvisor.dev/gvisor/pkg/test/testutil"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/sandbox"
)

const benchOverlayPages = 8192 // 32 MiB at 4 KiB pages.

func mountBenchTmpfs(b *testing.B, pattern string) (string, func()) {
	b.Helper()
	dir, err := os.MkdirTemp(testutil.TmpDir(), pattern)
	if err != nil {
		b.Fatalf("os.MkdirTemp failed: %v", err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		os.RemoveAll(dir)
		b.Fatalf("os.Chmod(%q) failed: %v", dir, err)
	}
	mounted := unix.Mount("tmpfs", dir, "tmpfs", 0, "mode=0777") == nil
	return dir, func() {
		if mounted {
			_ = unix.Unmount(dir, unix.MNT_DETACH)
		}
		_ = os.RemoveAll(dir)
	}
}

func makeBenchHostDir(b *testing.B, pattern string) (string, func()) {
	b.Helper()
	dir, err := os.MkdirTemp(testutil.TmpDir(), pattern)
	if err != nil {
		b.Fatalf("os.MkdirTemp failed: %v", err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		os.RemoveAll(dir)
		b.Fatalf("os.Chmod(%q) failed: %v", dir, err)
	}
	return dir, func() {
		_ = os.RemoveAll(dir)
	}
}

func makeBenchDir(b *testing.B, parent, name string) string {
	b.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0777); err != nil {
		b.Fatalf("os.MkdirAll(%q) failed: %v", dir, err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		b.Fatalf("os.Chmod(%q) failed: %v", dir, err)
	}
	return dir
}

func configureBenchOverlayConf(b *testing.B, baseConf *config.Config, memDir, filestoreDir string) config.Config {
	b.Helper()
	conf := *baseConf
	conf.AppMemoryFileDir = memDir
	conf.AppMemoryAccounting = config.AppMemoryAccountingAllocated
	if unix.Access("/sys/kernel/mm/transparent_hugepage/defrag", unix.W_OK) != nil {
		// Allow benchmarks to run inside unprivileged Bazel test sandboxes where
		// host sysfs and systemd cgroups are read-only.
		conf.HostSettings = config.HostSettingsIgnore
		conf.SystemdCgroup = false
	}
	if conf.Overlay2.Enabled() {
		if err := conf.Overlay2.Set("root:dir=" + filestoreDir + ",keep-filestore"); err != nil {
			b.Fatalf("Overlay2.Set: %v", err)
		}
	}
	return conf
}

func startBenchOverlayContainer(b *testing.B, baseConf *config.Config, app, memDir, filestoreDir, readyPath string) (*config.Config, *specs.Spec, string, *Container, func()) {
	b.Helper()
	conf := configureBenchOverlayConf(b, baseConf, memDir, filestoreDir)
	spec := testutil.NewSpecWithArgs(
		app,
		"memory-overlay",
		fmt.Sprintf("--pages=%d", benchOverlayPages),
		"--socket=/scratch/memoverlay.sock",
		"--ready-file="+readyPath,
	)
	if conf.Overlay2.Enabled() {
		spec.Root.Readonly = false
	}
	spec.Mounts = append(spec.Mounts, specs.Mount{
		Destination: "/scratch",
		Type:        "tmpfs",
	})
	_, bundleDir, cleanupBundle, err := testutil.SetupContainer(spec, &conf)
	if err != nil {
		b.Fatalf("SetupContainer: %v", err)
	}
	cont, err := New(&conf, Args{
		ID:        testutil.RandomContainerID(),
		Spec:      spec,
		BundleDir: bundleDir,
	})
	if err != nil {
		cleanupBundle()
		b.Fatalf("New: %v", err)
	}
	if err := cont.Start(&conf); err != nil {
		cont.Destroy()
		cleanupBundle()
		b.Fatalf("Start: %v", err)
	}
	if err := testutil.Poll(func() error {
		_, err := os.Stat(readyPath)
		return err
	}, 30*time.Second); err != nil {
		cont.Destroy()
		cleanupBundle()
		b.Fatalf("waiting for ready marker: %v", err)
	}
	return &conf, spec, bundleDir, cont, cleanupBundle
}

// BenchmarkMemoryFileOverlaySuspendResume benchmarks checkpointing a sandbox
// with PageStorageManual and exiting, then restoring with ReuseUpperLayer=true.
func BenchmarkMemoryFileOverlaySuspendResume(b *testing.B) {
	app, err := testutil.FindFile("test/cmd/test_app/test_app")
	if err != nil {
		b.Fatalf("FindFile(test_app): %v", err)
	}

	for _, bc := range benchmarkConfigs(b) {
		b.Run(bc.Name, func(b *testing.B) {
			b.StopTimer()
			b.ResetTimer()
			var samples []time.Duration
			var ckptTotal, restoreTotal time.Duration

			for i := 0; i < b.N; i++ {
				func() {
					workDir, cleanupTmpfs := mountBenchTmpfs(b, "bench-memoverlay-suspend")
					defer cleanupTmpfs()
					hostDir, cleanupHost := makeBenchHostDir(b, "bench-memoverlay-suspend-host")
					defer cleanupHost()
					memDir := makeBenchDir(b, workDir, "mem")
					filestoreDir := makeBenchDir(b, workDir, "fs")
					ckptDir := makeBenchDir(b, hostDir, "ckpt")
					readyPath := filepath.Join(hostDir, "ready")

					conf, spec, bundleDir, cont1, cleanupBundle := startBenchOverlayContainer(b, bc.Conf, app, memDir, filestoreDir, readyPath)
					defer cleanupBundle()
					defer func() {
						if cont1 != nil {
							cont1.Destroy()
						}
					}()

					var cont2 *Container
					defer func() {
						if cont2 != nil {
							cont2.Destroy()
						}
					}()

					var ckptDur, restoreDur time.Duration
					elapsed := testutil.Measure(b, func() {
						t0 := time.Now()
						if err = cont1.Checkpoint(conf, ckptDir, sandbox.CheckpointOpts{
							Compression:      statefile.CompressionLevelNone,
							ExcludePagesFile: true,
							Resume:           false,
						}); err != nil {
							return
						}
						if err = cont1.Destroy(); err != nil {
							return
						}
						cont1 = nil
						ckptDur = time.Since(t0)

						t1 := time.Now()
						cont2, err = New(conf, Args{
							ID:                testutil.RandomContainerID(),
							Spec:              spec,
							BundleDir:         bundleDir,
							CheckpointDirPath: ckptDir,
						})
						if err != nil {
							return
						}
						err = cont2.RestoreWithOpts(conf, sandbox.RestoreOpts{
							ImagePath:       ckptDir,
							DirectIO:        sandbox.DirectIOOff,
							ReuseUpperLayer: true,
						})
						restoreDur = time.Since(t1)
					})
					if err != nil {
						b.Fatalf("SuspendResume failed: %v", err)
					}
					samples = append(samples, elapsed)
					ckptTotal += ckptDur
					restoreTotal += restoreDur
				}()
			}

			b.ReportMetric(float64(ckptTotal.Microseconds())/float64(b.N)/1000.0, "checkpoint_ms")
			b.ReportMetric(float64(restoreTotal.Microseconds())/float64(b.N)/1000.0, "restore_ms")
			testutil.ReportPercentiles(b, samples)
		})
	}
}

// BenchmarkMemoryFileOverlayPseudoFork benchmarks checkpointing a sandbox with
// PageStorageManual and resuming, then restoring two sandboxes with
// ReuseUpperLayer=false sharing the lower layer file.
func BenchmarkMemoryFileOverlayPseudoFork(b *testing.B) {
	app, err := testutil.FindFile("test/cmd/test_app/test_app")
	if err != nil {
		b.Fatalf("FindFile(test_app): %v", err)
	}

	for _, bc := range benchmarkConfigs(b) {
		b.Run(bc.Name, func(b *testing.B) {
			b.StopTimer()
			b.ResetTimer()
			var samples []time.Duration
			var ckptTotal, restoreTotal time.Duration

			for i := 0; i < b.N; i++ {
				func() {
					workDir, cleanupTmpfs := mountBenchTmpfs(b, "bench-memoverlay-pseudofork")
					defer cleanupTmpfs()
					hostDir, cleanupHost := makeBenchHostDir(b, "bench-memoverlay-pseudofork-host")
					defer cleanupHost()
					memDir1 := makeBenchDir(b, workDir, "mem1")
					memDir2 := makeBenchDir(b, workDir, "mem2")
					memDir3 := makeBenchDir(b, workDir, "mem3")
					fsDir1 := makeBenchDir(b, workDir, "fs1")
					fsDir2 := makeBenchDir(b, workDir, "fs2")
					fsDir3 := makeBenchDir(b, workDir, "fs3")
					ckptDir := makeBenchDir(b, hostDir, "ckpt")
					readyPath := filepath.Join(hostDir, "ready")

					conf1, spec, bundleDir, cont1, cleanupBundle := startBenchOverlayContainer(b, bc.Conf, app, memDir1, fsDir1, readyPath)
					defer cleanupBundle()
					defer cont1.Destroy()

					conf2 := configureBenchOverlayConf(b, conf1, memDir2, fsDir2)
					conf3 := configureBenchOverlayConf(b, conf1, memDir3, fsDir3)

					var cont2, cont3 *Container
					defer func() {
						if cont2 != nil {
							cont2.Destroy()
						}
						if cont3 != nil {
							cont3.Destroy()
						}
					}()

					var ckptDur, restoreDur time.Duration
					elapsed := testutil.Measure(b, func() {
						t0 := time.Now()
						if err = cont1.Checkpoint(conf1, ckptDir, sandbox.CheckpointOpts{
							Compression:      statefile.CompressionLevelNone,
							ExcludePagesFile: true,
							Resume:           true,
						}); err != nil {
							return
						}
						ckptDur = time.Since(t0)

						t1 := time.Now()
						cont2, err = New(&conf2, Args{
							ID:                testutil.RandomContainerID(),
							Spec:              spec,
							BundleDir:         bundleDir,
							CheckpointDirPath: ckptDir,
						})
						if err != nil {
							return
						}
						if err = cont2.RestoreWithOpts(&conf2, sandbox.RestoreOpts{
							ImagePath:       ckptDir,
							DirectIO:        sandbox.DirectIOOff,
							ReuseUpperLayer: false,
						}); err != nil {
							return
						}

						cont3, err = New(&conf3, Args{
							ID:                testutil.RandomContainerID(),
							Spec:              spec,
							BundleDir:         bundleDir,
							CheckpointDirPath: ckptDir,
						})
						if err != nil {
							return
						}
						err = cont3.RestoreWithOpts(&conf3, sandbox.RestoreOpts{
							ImagePath:       ckptDir,
							DirectIO:        sandbox.DirectIOOff,
							ReuseUpperLayer: false,
						})
						restoreDur = time.Since(t1)
					})
					if err != nil {
						b.Fatalf("PseudoFork failed: %v", err)
					}
					samples = append(samples, elapsed)
					ckptTotal += ckptDur
					restoreTotal += restoreDur
				}()
			}

			b.ReportMetric(float64(ckptTotal.Microseconds())/float64(b.N)/1000.0, "checkpoint_resume_ms")
			b.ReportMetric(float64(restoreTotal.Microseconds())/float64(b.N)/1000.0, "restore_two_ms")
			testutil.ReportPercentiles(b, samples)
		})
	}
}

// BenchmarkMemoryFileOverlayIncrementalSnapshots benchmarks checkpointing a
// sandbox with PageStorageManual and exiting, then restoring two sandboxes with
// ReuseUpperLayer=false sharing the lower layer file.
func BenchmarkMemoryFileOverlayIncrementalSnapshots(b *testing.B) {
	app, err := testutil.FindFile("test/cmd/test_app/test_app")
	if err != nil {
		b.Fatalf("FindFile(test_app): %v", err)
	}

	for _, bc := range benchmarkConfigs(b) {
		b.Run(bc.Name, func(b *testing.B) {
			b.StopTimer()
			b.ResetTimer()
			var samples []time.Duration
			var ckptTotal, restoreTotal time.Duration

			for i := 0; i < b.N; i++ {
				func() {
					workDir, cleanupTmpfs := mountBenchTmpfs(b, "bench-memoverlay-incremental")
					defer cleanupTmpfs()
					hostDir, cleanupHost := makeBenchHostDir(b, "bench-memoverlay-incremental-host")
					defer cleanupHost()
					memDir1 := makeBenchDir(b, workDir, "mem1")
					memDir2 := makeBenchDir(b, workDir, "mem2")
					memDir3 := makeBenchDir(b, workDir, "mem3")
					fsDir1 := makeBenchDir(b, workDir, "fs1")
					fsDir2 := makeBenchDir(b, workDir, "fs2")
					fsDir3 := makeBenchDir(b, workDir, "fs3")
					ckptDir := makeBenchDir(b, hostDir, "ckpt")
					readyPath := filepath.Join(hostDir, "ready")

					conf1, spec, bundleDir, cont1, cleanupBundle := startBenchOverlayContainer(b, bc.Conf, app, memDir1, fsDir1, readyPath)
					defer cleanupBundle()
					defer func() {
						if cont1 != nil {
							cont1.Destroy()
						}
					}()

					conf2 := configureBenchOverlayConf(b, conf1, memDir2, fsDir2)
					conf3 := configureBenchOverlayConf(b, conf1, memDir3, fsDir3)

					var cont2, cont3 *Container
					defer func() {
						if cont2 != nil {
							cont2.Destroy()
						}
						if cont3 != nil {
							cont3.Destroy()
						}
					}()

					var ckptDur, restoreDur time.Duration
					elapsed := testutil.Measure(b, func() {
						t0 := time.Now()
						if err = cont1.Checkpoint(conf1, ckptDir, sandbox.CheckpointOpts{
							Compression:      statefile.CompressionLevelNone,
							ExcludePagesFile: true,
							Resume:           false,
						}); err != nil {
							return
						}
						if err = cont1.Destroy(); err != nil {
							return
						}
						cont1 = nil
						ckptDur = time.Since(t0)

						t1 := time.Now()
						cont2, err = New(&conf2, Args{
							ID:                testutil.RandomContainerID(),
							Spec:              spec,
							BundleDir:         bundleDir,
							CheckpointDirPath: ckptDir,
						})
						if err != nil {
							return
						}
						if err = cont2.RestoreWithOpts(&conf2, sandbox.RestoreOpts{
							ImagePath:       ckptDir,
							DirectIO:        sandbox.DirectIOOff,
							ReuseUpperLayer: false,
						}); err != nil {
							return
						}

						cont3, err = New(&conf3, Args{
							ID:                testutil.RandomContainerID(),
							Spec:              spec,
							BundleDir:         bundleDir,
							CheckpointDirPath: ckptDir,
						})
						if err != nil {
							return
						}
						err = cont3.RestoreWithOpts(&conf3, sandbox.RestoreOpts{
							ImagePath:       ckptDir,
							DirectIO:        sandbox.DirectIOOff,
							ReuseUpperLayer: false,
						})
						restoreDur = time.Since(t1)
					})
					if err != nil {
						b.Fatalf("IncrementalSnapshots failed: %v", err)
					}
					samples = append(samples, elapsed)
					ckptTotal += ckptDur
					restoreTotal += restoreDur
				}()
			}

			b.ReportMetric(float64(ckptTotal.Microseconds())/float64(b.N)/1000.0, "checkpoint_ms")
			b.ReportMetric(float64(restoreTotal.Microseconds())/float64(b.N)/1000.0, "restore_two_ms")
			testutil.ReportPercentiles(b, samples)
		})
	}
}
