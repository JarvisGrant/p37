//go:build linux

package remotesync

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// socketMarkControl 给 socket 设置 SO_MARK。
//
// SO_MARK 需要 CAP_NET_ADMIN；失败时保持原行为（不阻断下载），与 P36 Agent 的
// 隧道直连策略一致：生产节点以 root 运行，节点上的 `ip rule fwmark 0x36 lookup main`
// 会让标记流量直接走主路由。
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
