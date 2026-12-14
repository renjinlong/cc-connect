//go:build unix

package tuitui

import (
	"errors"
	"os"
	"syscall"
)

func tryCrewFileLock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errWorkspaceBusy
		}
		return nil, err
	}
	return file, nil
}
