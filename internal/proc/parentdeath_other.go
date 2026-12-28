//go:build !windows && !linux

package proc

import "syscall"

func configureParentDeath(*syscall.SysProcAttr) {}
