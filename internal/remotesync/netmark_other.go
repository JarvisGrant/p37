//go:build !linux

package remotesync

import "syscall"

// 非 Linux：不支持 SO_MARK，保持默认路由（本地开发/测试不影响）。
func socketMarkControl(mark int) func(network, address string, c syscall.RawConn) error {
	return nil
}
