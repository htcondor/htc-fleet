//go:build !linux

package pelicanplugin

import "syscall"

func withParent() *syscall.SysProcAttr { return nil }
