// Copyright 2019 The gVisor Authors.
//
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file or at
// https://developers.google.com/open-source/licenses/bsd.

// Package sync provides synchronization primitives.
//
// +checkalignedignore
package sync

// RWLocker represents an object that can be locked and unlocked for reading or
// writing, and atomically downgraded from a write lock to a read lock.
type RWLocker interface {
	Lock()
	Unlock()
	RLock()
	RUnlock()
	DowngradeLock()
}
