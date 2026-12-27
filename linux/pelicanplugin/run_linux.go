package pelicanplugin

import "syscall"

// withParent makes the plugin end when this program does.
func withParent() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
