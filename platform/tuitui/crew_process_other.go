//go:build !unix

package tuitui

import "os/exec"

func preparePatrol(cmd *exec.Cmd) {}

func crewProcessAlive(pid int) bool { return true }
