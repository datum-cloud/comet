// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"syscall"
)

const (
	// socketDirPrefix starts the name of every socket directory. The runner
	// holds a lock on its directory for as long as it uses it.
	socketDirPrefix = "comet-provider-"

	// startingDirPrefix starts a socket directory's name until the runner
	// holds its lock, so that no other run takes a new directory for one
	// left behind.
	startingDirPrefix = "comet-starting-"
)

// newSocketDir makes a private directory in the temporary directory and locks
// it. The returned function releases the lock, after the directory is removed.
func newSocketDir() (dir string, unlock func(), err error) {
	starting, err := os.MkdirTemp("", startingDirPrefix)
	if err != nil {
		return "", nil, err
	}
	lock, err := lockDir(starting)
	if err != nil {
		_ = os.Remove(starting)

		return "", nil, err
	}
	// The name MkdirTemp chose is unused under the other prefix as well,
	// unless a run of the same instant drew the same random number.
	dir = filepath.Join(filepath.Dir(starting), socketDirPrefix+filepath.Base(starting)[len(startingDirPrefix):])
	if err := os.Rename(starting, dir); err != nil {
		_ = os.Remove(starting)
		_ = lock.Close()

		return "", nil, err
	}

	return dir, func() { _ = lock.Close() }, nil
}

// lockDir opens the directory at path, which must not be a symbolic link, and
// takes an exclusive lock on it without waiting. The lock ends when the file
// is closed, and so when the process ends however it ends.
func lockDir(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()

		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}

	return f, nil
}

// removeStaleSocketDirs removes the socket directories in the temporary
// directory that this user's earlier runs left behind: those no process holds
// a lock on, because the run that made them was killed before it could remove
// them. It reports nothing: a directory it cannot remove stays for the next
// run.
func removeStaleSocketDirs() {
	paths, err := filepath.Glob(filepath.Join(os.TempDir(), socketDirPrefix+"*"))
	if err != nil {
		return
	}
	for _, path := range paths {
		lock, err := lockDir(path)
		if err != nil {
			// In use, gone, or not a directory.
			continue
		}
		info, err := lock.Stat()
		if stat, ok := info.Sys().(*syscall.Stat_t); err == nil && ok && int(stat.Uid) == os.Geteuid() {
			_ = os.RemoveAll(path) //nolint:gosec // G703: a directory of this user's under the runner's own prefix
		}
		_ = lock.Close()
	}
}
