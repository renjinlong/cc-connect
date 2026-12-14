//go:build !unix

package tuitui

import "os"

func tryCrewFileLock(string) (*os.File, error) { return nil, errWorkspaceCheck }
