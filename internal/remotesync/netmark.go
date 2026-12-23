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
// P36 Agent 在宿主执行应用卷快照（p37 snapshot push/restore）时把它设为 0x36，
// 配合节点上的 `ip rule fwmark 0x36 lookup main priority 100` 让流量强制走主路由，
// 不进入 mihomo TUN，也不依赖 fake-ip 的域名反向映射，确保宿主到 OSS 不经代理。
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
//   - TCP 与 DNS 查询的 socket 都打 SO_MARK，配合 fwmark 规则走主路由；
//   - 不走环境变量代理，避免被 HTTP(S)_PROXY 重新带回代理/TUN；
//   - DNS 解析同样走带 mark 的 socket，不依赖 mihomo 的 fake-ip 映射。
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
	// IPv4 优先，与 P36 Agent 的出站策略保持一致（避免 IPv6 半残宿主直接失败）。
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
