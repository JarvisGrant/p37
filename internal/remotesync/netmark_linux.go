//go:build linux

package remotesync

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// socketMarkControl 给 socket 设置 SO_MARK。
//
// SO_MARK 需要 CAP_NET_ADMIN；设置失败时保持默认路由、不阻断请求，
// 标记后的流量如何路由由运行环境配置决定。
func socketMarkControl(mark int) func(network, address string, c syscall.RawConn) error {
	if mark == 0 {
		return nil
	}
	return func(network, address string, c syscall.RawConn) error {
		_ = c.Control(func(fd uintptr) {
			_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, mark)
		})
		return nil
	}
}
