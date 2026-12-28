//go:build linux

package proc

import "syscall"

func configureParentDeath(a *syscall.SysProcAttr) { a.Pdeathsig = syscall.SIGKILL }
