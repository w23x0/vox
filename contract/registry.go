package contract

import (
	"fmt"
	"sort"
	"sync"
)

// 编译期注册表，仿 database/sql：driver 包在 init() 里调用 Register，
// 可执行文件用空白 import（_ "…/drivers/echo"）决定编进哪些 driver。
//
// 这是全仓唯一的包级变量。它不是运行时状态，而是"这个二进制里编进了哪些代码"的目录：
// 只在 init 阶段写入，之后只读，不属于任何租户。
var (
	regMu   sync.RWMutex
	drivers = map[string]Driver{}
)

// Register 注册一个 driver。重名或 nil 直接 panic——这是编程错误，应在启动时暴露。
func Register(name string, d Driver) {
	regMu.Lock()
	defer regMu.Unlock()
	if d == nil {
		panic("contract: Register driver is nil")
	}
	if _, dup := drivers[name]; dup {
		panic(fmt.Sprintf("contract: Register called twice for driver %q", name))
	}
	drivers[name] = d
}

// Lookup 按名字取 driver。
func Lookup(name string) (Driver, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	d, ok := drivers[name]
	return d, ok
}

// Drivers 返回已注册的 driver 名（排序后）。
func Drivers() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	names := make([]string, 0, len(drivers))
	for n := range drivers {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
