package pluginhost

import (
	"os/exec"
	"syscall"
)

// setDeathSignal：App 进程没了（包括崩溃），内核给插件发 SIGTERM，不留下孤儿进程。
func setDeathSignal(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
