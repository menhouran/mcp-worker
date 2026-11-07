package mcpserver

import (
	"crypto/subtle"
	"errors"
	"net"
	"net/url"
	"strings"
)

// URL / SSRF 预检
//
// 原实现来自 worker-common（已随工作区清理丢失，远端 404）。这里内联，
// 语义保持不变：只放行 http/https 的公网地址；调用方在真正 fetch 前用它
// 拦掉内网、回环、链路本地与云元数据地址。

// parseHTTPURL 解析并校验 scheme，返回 *url.URL 与主机名（不含端口）。
func parseHTTPURL(raw string) (*url.URL, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, "", errors.New("URL 无法解析")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, "", errors.New("URL 只支持 http/https")
	}
	host := u.Hostname()
	if host == "" {
		return nil, "", errors.New("URL 缺少主机名")
	}
	return u, host, nil
}

// isPrivateIP 判断 host 是否为不可访问的内网/保留地址。
// host 是域名时返回 false——DNS 解析交给运行时 fetch，这里只做字面量拦截。
func isPrivateIP(host string) bool {
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") ||
		strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".internal") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	switch {
	case v4[0] == 0: // 0.0.0.0/8
		return true
	case v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127: // 100.64.0.0/10 CGNAT
		return true
	case v4[0] == 198 && (v4[1] == 18 || v4[1] == 19): // 198.18.0.0/15 benchmark
		return true
	case v4[0] >= 240: // 240.0.0.0/4 reserved
		return true
	}
	return false
}

// timingSafeEqual 常量时间字符串比较。
func timingSafeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
