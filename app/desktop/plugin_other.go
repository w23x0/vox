//go:build !linux

package desktop

import "os/exec"

func configurePluginProcess(cmd *exec.Cmd) {}
