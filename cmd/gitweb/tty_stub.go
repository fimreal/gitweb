//go:build !linux && !darwin

package main

import "os"

// isTerminal 只在 linux/darwin 上实现真正的 ioctl 探测；其它平台保留编译能力，
// 一律按「非终端」处理 —— 即必须显式 --yes 才会执行升级。
// 不支持的目标平台由升级链路自身的平台校验拒绝，这里不重复加判断。
func isTerminal(f *os.File) bool {
	return false
}
