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

package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/subcommands"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/runsc/flag"
)

const (
	memOverlayTmpfsPages   = 64
	memOverlayRootfsPages  = 16
	memOverlayDefaultTag   = "init"
	memOverlayTmpfsInitTag = "tmpfs-init"
	memOverlayRootInitTag  = "ovl-init"
)

type memoryOverlay struct {
	client      bool
	cmd         string
	socket      string
	pages       int
	tmpfsFile   string
	overlayFile string
	readyFile   string
}

// Name implements subcommands.Command.Name.
func (*memoryOverlay) Name() string { return "memory-overlay" }

// Synopsis implements subcommands.Command.Synopsis.
func (*memoryOverlay) Synopsis() string {
	return "allocates, verifies, and mutates MemoryFile-backed pages across checkpoint/restore"
}

// Usage implements subcommands.Command.Usage.
func (*memoryOverlay) Usage() string {
	return "memory-overlay [--pages=N] [--socket=/scratch/memoverlay.sock] [--client --cmd=...]\n"
}

// SetFlags implements subcommands.Command.SetFlags.
func (m *memoryOverlay) SetFlags(f *flag.FlagSet) {
	f.BoolVar(&m.client, "client", false, "send a single control command to a running memory-overlay daemon")
	f.StringVar(&m.cmd, "cmd", "", "command to send in --client mode")
	f.StringVar(&m.socket, "socket", "/scratch/memoverlay.sock", "path to control unix domain socket")
	f.IntVar(&m.pages, "pages", 4096, "number of anonymous pages to allocate in daemon mode")
	f.StringVar(&m.tmpfsFile, "tmpfs-file", "", "if set, path to a tmpfs file to mmap MAP_SHARED")
	f.StringVar(&m.overlayFile, "overlay-file", "", "if set, path to a file on an overlaid filesystem to read/write")
	f.StringVar(&m.readyFile, "ready-file", "", "if set, path to atomically create once daemon is ready")
}

func memOverlaySeed(pageIdx int, tag string) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(pageIdx))
	_, _ = h.Write(buf[:])
	_, _ = h.Write([]byte(tag))
	s := h.Sum64()
	if s == 0 {
		return 1
	}
	return s
}

func fillPage(page []byte, pageIdx int, tag string) {
	x := memOverlaySeed(pageIdx, tag)
	for off := 0; off+8 <= len(page); off += 8 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		binary.LittleEndian.PutUint64(page[off:off+8], x)
	}
}

func verifyPage(page []byte, pageIdx int, tag string) error {
	x := memOverlaySeed(pageIdx, tag)
	for off := 0; off+8 <= len(page); off += 8 {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		got := binary.LittleEndian.Uint64(page[off : off+8])
		if got != x {
			return fmt.Errorf("page %d byte %d (tag=%q): got %#x, want %#x", pageIdx, off, tag, got, x)
		}
	}
	return nil
}

func (m *memoryOverlay) runClient() subcommands.ExitStatus {
	if m.cmd == "" {
		fmt.Fprintln(os.Stderr, "--cmd is required with --client")
		return subcommands.ExitUsageError
	}
	conn, err := net.Dial("unix", m.socket)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial %q: %v\n", m.socket, err)
		return subcommands.ExitFailure
	}
	defer conn.Close()

	if _, err := fmt.Fprintf(conn, "%s\n", m.cmd); err != nil {
		fmt.Fprintf(os.Stderr, "write command %q: %v\n", m.cmd, err)
		return subcommands.ExitFailure
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		fmt.Fprintf(os.Stderr, "read reply for %q: %v\n", m.cmd, err)
		return subcommands.ExitFailure
	}
	reply = strings.TrimSpace(reply)
	if !strings.HasPrefix(reply, "OK") {
		fmt.Fprintf(os.Stderr, "daemon error for %q: %s\n", m.cmd, reply)
		return subcommands.ExitFailure
	}
	fmt.Println(reply)
	return subcommands.ExitSuccess
}

// Execute implements subcommands.Command.Execute.
func (m *memoryOverlay) Execute(_ context.Context, _ *flag.FlagSet, _ ...any) subcommands.ExitStatus {
	if m.client {
		return m.runClient()
	}
	if m.pages <= 0 {
		fmt.Fprintln(os.Stderr, "--pages must be > 0")
		return subcommands.ExitUsageError
	}

	pageSize := unix.Getpagesize()
	anonBytes := m.pages * pageSize
	anonMap, err := unix.Mmap(-1, 0, anonBytes, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		fmt.Fprintf(os.Stderr, "anonymous mmap(%d): %v\n", anonBytes, err)
		return subcommands.ExitFailure
	}
	defer unix.Munmap(anonMap)

	for p := 0; p < m.pages; p++ {
		fillPage(anonMap[p*pageSize:(p+1)*pageSize], p, memOverlayDefaultTag)
	}

	var (
		tf       *os.File
		tmpfsMap []byte
	)
	if m.tmpfsFile != "" {
		if err := os.MkdirAll(filepath.Dir(m.tmpfsFile), 0777); err != nil {
			fmt.Fprintf(os.Stderr, "MkdirAll(%q): %v\n", filepath.Dir(m.tmpfsFile), err)
			return subcommands.ExitFailure
		}
		var err error
		tf, err = os.OpenFile(m.tmpfsFile, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "OpenFile(%q): %v\n", m.tmpfsFile, err)
			return subcommands.ExitFailure
		}
		defer tf.Close()
		tmpfsBytes := memOverlayTmpfsPages * pageSize
		if err := tf.Truncate(int64(tmpfsBytes)); err != nil {
			fmt.Fprintf(os.Stderr, "Truncate(%q): %v\n", m.tmpfsFile, err)
			return subcommands.ExitFailure
		}
		tmpfsMap, err = unix.Mmap(int(tf.Fd()), 0, tmpfsBytes, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tmpfs mmap(%q): %v\n", m.tmpfsFile, err)
			return subcommands.ExitFailure
		}
		defer unix.Munmap(tmpfsMap)
		for p := 0; p < memOverlayTmpfsPages; p++ {
			fillPage(tmpfsMap[p*pageSize:(p+1)*pageSize], p, memOverlayTmpfsInitTag)
		}
	}

	if m.overlayFile != "" {
		if err := os.MkdirAll(filepath.Dir(m.overlayFile), 0777); err != nil {
			fmt.Fprintf(os.Stderr, "MkdirAll(%q): %v\n", filepath.Dir(m.overlayFile), err)
			return subcommands.ExitFailure
		}
		ovlBuf := make([]byte, memOverlayRootfsPages*pageSize)
		for p := 0; p < memOverlayRootfsPages; p++ {
			fillPage(ovlBuf[p*pageSize:(p+1)*pageSize], p, memOverlayRootInitTag)
		}
		if err := os.WriteFile(m.overlayFile, ovlBuf, 0644); err != nil {
			fmt.Fprintf(os.Stderr, "WriteFile(%q): %v\n", m.overlayFile, err)
			return subcommands.ExitFailure
		}
	}

	if err := os.MkdirAll(filepath.Dir(m.socket), 0777); err != nil {
		fmt.Fprintf(os.Stderr, "MkdirAll(%q): %v\n", filepath.Dir(m.socket), err)
		return subcommands.ExitFailure
	}
	_ = os.Remove(m.socket)
	ln, err := net.Listen("unix", m.socket)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Listen(%q): %v\n", m.socket, err)
		return subcommands.ExitFailure
	}
	defer ln.Close()

	if m.readyFile != "" {
		if err := writeControlMarker(filepath.Dir(m.readyFile), filepath.Base(m.readyFile), "ready\n"); err != nil {
			fmt.Fprintf(os.Stderr, "write ready file %q: %v\n", m.readyFile, err)
			return subcommands.ExitFailure
		}
	}

	handleCmd := func(line string) (reply string, quit bool) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			return "ERR empty command", false
		}
		switch fields[0] {
		case "QUIT":
			return "OK", true
		case "VERIFY":
			if len(fields) != 4 {
				return "ERR usage: VERIFY <stride> <offset> <tag>", false
			}
			stride, err := strconv.Atoi(fields[1])
			if err != nil || stride < 0 {
				return fmt.Sprintf("ERR invalid stride %q", fields[1]), false
			}
			offset, err := strconv.Atoi(fields[2])
			if err != nil || offset < 0 {
				return fmt.Sprintf("ERR invalid offset %q", fields[2]), false
			}
			tag := fields[3]
			for p := 0; p < m.pages; p++ {
				wantTag := memOverlayDefaultTag
				if stride > 0 && p >= offset && (p-offset)%stride == 0 {
					wantTag = tag
				}
				if err := verifyPage(anonMap[p*pageSize:(p+1)*pageSize], p, wantTag); err != nil {
					return "ERR anon " + err.Error(), false
				}
			}
			if len(tmpfsMap) > 0 {
				for p := 0; p < memOverlayTmpfsPages; p++ {
					wantTag := memOverlayTmpfsInitTag
					if stride > 0 && p >= offset && (p-offset)%stride == 0 {
						wantTag = tag
					}
					if err := verifyPage(tmpfsMap[p*pageSize:(p+1)*pageSize], p, wantTag); err != nil {
						return "ERR tmpfs " + err.Error(), false
					}
				}
			}
			if m.overlayFile != "" {
				ovlData, err := os.ReadFile(m.overlayFile)
				if err != nil {
					return fmt.Sprintf("ERR overlay ReadFile: %v", err), false
				}
				if len(ovlData) != memOverlayRootfsPages*pageSize {
					return fmt.Sprintf("ERR overlay size got %d want %d", len(ovlData), memOverlayRootfsPages*pageSize), false
				}
				for p := 0; p < memOverlayRootfsPages; p++ {
					wantTag := memOverlayRootInitTag
					if stride > 0 && p >= offset && (p-offset)%stride == 0 {
						wantTag = tag
					}
					if err := verifyPage(ovlData[p*pageSize:(p+1)*pageSize], p, wantTag); err != nil {
						return "ERR overlay " + err.Error(), false
					}
				}
			}
			return "OK", false

		case "MUTATE":
			if len(fields) != 4 {
				return "ERR usage: MUTATE <stride> <offset> <tag>", false
			}
			stride, err := strconv.Atoi(fields[1])
			if err != nil || stride <= 0 {
				return fmt.Sprintf("ERR invalid stride %q", fields[1]), false
			}
			offset, err := strconv.Atoi(fields[2])
			if err != nil || offset < 0 {
				return fmt.Sprintf("ERR invalid offset %q", fields[2]), false
			}
			tag := fields[3]
			for p := offset; p < m.pages; p += stride {
				fillPage(anonMap[p*pageSize:(p+1)*pageSize], p, tag)
			}
			if len(tmpfsMap) > 0 {
				// Mutate odd pages through pwrite(2) while tmpfsMap is
				// MAP_SHARED in the same address space, and even pages through
				// the mapping directly.
				pageBuf := make([]byte, pageSize)
				for p := offset; p < memOverlayTmpfsPages; p += stride {
					if p%2 == 1 {
						fillPage(pageBuf, p, tag)
						if _, err := tf.WriteAt(pageBuf, int64(p*pageSize)); err != nil {
							return fmt.Sprintf("ERR tmpfs WriteAt(%d): %v", p, err), false
						}
					} else {
						fillPage(tmpfsMap[p*pageSize:(p+1)*pageSize], p, tag)
					}
				}
			}
			if m.overlayFile != "" {
				f, err := os.OpenFile(m.overlayFile, os.O_RDWR, 0)
				if err != nil {
					return fmt.Sprintf("ERR overlay OpenFile: %v", err), false
				}
				pageBuf := make([]byte, pageSize)
				for p := offset; p < memOverlayRootfsPages; p += stride {
					fillPage(pageBuf, p, tag)
					if _, err := f.WriteAt(pageBuf, int64(p*pageSize)); err != nil {
						_ = f.Close()
						return fmt.Sprintf("ERR overlay WriteAt(%d): %v", p, err), false
					}
				}
				if err := f.Close(); err != nil {
					return fmt.Sprintf("ERR overlay Close: %v", err), false
				}
			}
			return "OK", false

		default:
			return fmt.Sprintf("ERR unknown command %q", fields[0]), false
		}
	}

	for {
		conn, err := ln.Accept()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Accept: %v\n", err)
			return subcommands.ExitFailure
		}
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			_ = conn.Close()
			continue
		}
		reply, quit := handleCmd(strings.TrimSpace(line))
		_, _ = fmt.Fprintf(conn, "%s\n", reply)
		_ = conn.Close()
		if quit {
			return subcommands.ExitSuccess
		}
	}
}
