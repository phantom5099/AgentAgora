// 本文件实现基于本机活跃网卡的局域网/私网候选访问 URL 推导纯函数。
package mobile

import (
	"net"
	"net/netip"
	"sort"
	"strings"
)

// detectCandidateURLs 依据移动端实际监听地址枚举非回环局域网/私网候选访问地址。
func detectCandidateURLs(listenAddr string) []string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listenAddr))
	if err != nil || port == "" {
		return []string{}
	}
	if host != "" && host != "0.0.0.0" && host != "::" {
		addr, perr := netip.ParseAddr(host)
		if perr == nil && addr.IsLoopback() {
			return []string{}
		}
		if strings.EqualFold(host, "localhost") {
			return []string{}
		}
		return []string{"http://" + net.JoinHostPort(host, port)}
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return []string{}
	}
	lanAddrs := make([]string, 0, 4)
	cgnatAddrs := make([]string, 0, 2)
	cgnatPrefix := netip.MustParsePrefix("100.64.0.0/10")

	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, aerr := iface.Addrs()
		if aerr != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(v4)
			if !ok || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() {
				continue
			}
			urlStr := "http://" + net.JoinHostPort(addr.String(), port)
			if cgnatPrefix.Contains(addr) {
				cgnatAddrs = append(cgnatAddrs, urlStr)
			} else if addr.IsPrivate() {
				lanAddrs = append(lanAddrs, urlStr)
			}
		}
	}
	sort.Strings(lanAddrs)
	sort.Strings(cgnatAddrs)
	return append(lanAddrs, cgnatAddrs...)
}
