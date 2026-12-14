//go:build !unix

package tuitui

import "os/exec"

func preparePatrol(cmd *exec.Cmd) {}
