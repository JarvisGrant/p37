package remotesync

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// EnvSocketMark 控制 S3 出站 socket 的 SO_MARK。
//
// 部署环境需要按主机路由策略指定 S3 出站路径时，可通过该环境变量传入非零 mark；
// 未设置或为 0 时保持默认行为。具体路由规则由运行环境配置。
const EnvSocketMark = "P37_SOCKET_MARK"

func socketMarkFromEnv() (int, error) {
	raw := strings.TrimSpace(os.Getenv(EnvSocketMark))
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 0, 32)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("remotesync: 非法 %s=%q", EnvSocketMark, raw)
	}
	return int(n), nil
}

// newMarkedHTTPClient 构造带 socket mark 的 S3 HTTP 客户端：
//   - TCP 与 DNS 查询的 socket 都打 SO_MARK，便于运行环境按标记路由；
//   - 不走环境变量代理，避免被 HTTP(S)_PROXY 重新带回代理；
//   - DNS 解析同样走带 mark 的 socket，不依赖外部代理的域名映射。
func newMarkedHTTPClient(mark int) *http.Client {
	control := socketMarkControl(mark)
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 5 * time.Second, Control: control}
			return d.DialContext(ctx, network, addr)
		},
	}
	base, _ := http.DefaultTransport.(*http.Transport)
	var tr *http.Transport
	if base != nil {
		tr = base.Clone()
	} else {
		tr = &http.Transport{}
	}
	tr.Proxy = nil
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: control}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialWithResolver(ctx, dialer, resolver, network, addr)
	}
	return &http.Client{Transport: tr}
}

func dialWithResolver(ctx context.Context, dialer *net.Dialer, resolver *net.Resolver, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return dialer.DialContext(ctx, network, addr)
	}
	if ip := net.ParseIP(host); ip != nil {
		return dialer.DialContext(ctx, network, addr)
	}
	ips, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("remotesync: 解析 %q 未得到任何地址", host)
	}
	// IPv4 优先，兼容 IPv6 不可用的运行环境。
	ordered := make([]net.IPAddr, 0, len(ips))
	for _, ip := range ips {
		if ip.IP.To4() != nil {
			ordered = append(ordered, ip)
		}
	}
	for _, ip := range ips {
		if ip.IP.To4() == nil {
			ordered = append(ordered, ip)
		}
	}
	var lastErr error
	for _, ip := range ordered {
		conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("remotesync: %q 没有可用地址", host)
	}
	return nil, lastErr
}
