package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/matsuridayo/libneko/iphlpapi"

	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet"
	"golang.org/x/sys/windows"
)

const (
	nekorayTunName    = "nekoray-tun"
	ifTypePropVirtual = 53
)

type windowsAdapterInfo struct {
	index           uint32
	friendlyName    string
	ifType          uint32
	operStatus      uint32
	ipv4Metric      uint32
	hasGateway      bool
	dnsServers      []netip.Addr
	unicastPrefixes []netip.Prefix
}

// https://docs.microsoft.com/en-us/windows/win32/api/ipmib/ns-ipmib-mib_ipforwardrow
var routes []iphlpapi.RouteRow
var interfaces []net.Interface
var adapters map[uint32]windowsAdapterInfo
var lock sync.Mutex
var tunDirectResolver *net.Resolver
var routeRefreshPending atomic.Bool

var (
	defaultTunIPv4Prefix = netip.MustParsePrefix("172.19.0.0/28")
	defaultTunIPv6Prefix = netip.MustParsePrefix("fdfe:dcba:9876::/126")
)

type windowsProtectedSystemDialer struct {
	internet.SystemDialer
}

func (d *windowsProtectedSystemDialer) Dial(ctx context.Context, source xnet.Address, destination xnet.Destination, sockopt *internet.SocketConfig) (net.Conn, error) {
	// Xray's dialer controller sees the local address for unconnected UDP
	// sockets. Leaving it unspecified would bind
	// even a loopback SOCKS relay to the physical interface while TUN is active.
	// Use a loopback source for that case; all other routes keep their existing
	// interface protection, and explicit source/socket settings are preserved.
	if destination.Network == xnet.Network_UDP && destination.Address.Family().IsIP() && destination.Address.IP().IsLoopback() &&
		(source == nil || (source.Family().IsIP() && source.IP().IsUnspecified())) &&
		(sockopt == nil || len(sockopt.BindAddress) == 0 || sockopt.BindPort == 0) {
		if destination.Address.Family().IsIPv4() {
			source = xnet.LocalHostIP
		} else {
			source = xnet.LocalHostIPv6
		}
	}
	if destination.Address != nil && destination.Address.Family().IsDomain() &&
		!strings.EqualFold(destination.Address.Domain(), "localhost") && tunDirectResolver != nil && getNekorayTunIndex() != 0 {
		lookupNetwork := "ip"
		preferIPv6 := false
		if source != nil && source.Family().IsIPv4() {
			lookupNetwork = "ip4"
		} else if source != nil && source.Family().IsIPv6() {
			lookupNetwork = "ip6"
			preferIPv6 = true
		}
		resolvedIPs, err := tunDirectResolver.LookupIP(ctx, lookupNetwork, destination.Address.Domain())
		if err != nil {
			return nil, err
		}
		orderedIPs := orderResolvedIPs(resolvedIPs, preferIPv6)
		if len(orderedIPs) == 0 {
			return nil, fmt.Errorf("no IP address resolved for %s", destination.Address.Domain())
		}
		if destination.Network == xnet.Network_TCP {
			var lastErr error
			for _, ip := range orderedIPs {
				if ctx.Err() != nil {
					if lastErr != nil {
						return nil, lastErr
					}
					return nil, ctx.Err()
				}
				resolvedDest := destination
				resolvedDest.Address = xnet.IPAddress(ip)
				conn, dialErr := d.SystemDialer.Dial(ctx, source, resolvedDest, sockopt)
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		}
		resolvedDest := destination
		resolvedDest.Address = xnet.IPAddress(orderedIPs[0])
		return d.SystemDialer.Dial(ctx, source, resolvedDest, sockopt)
	}
	return d.SystemDialer.Dial(ctx, source, destination, sockopt)
}

func orderResolvedIPs(ips []net.IP, preferIPv6 bool) []net.IP {
	var v4, v6 []net.IP
	for _, ip := range ips {
		if ip == nil {
			continue
		}
		if ip4 := ip.To4(); ip4 != nil {
			v4 = append(v4, ip4)
		} else if ip16 := ip.To16(); ip16 != nil {
			v6 = append(v6, ip16)
		}
	}
	if preferIPv6 {
		return append(v6, v4...)
	}
	return append(v4, v6...)
}

func installWindowsProtectedSystemDialer(controller func(string, string, syscall.RawConn) error) error {
	// This fixed Xray API has no dialer getter. Registration succeeds only for
	// its default dialer; an already installed custom dialer must stay in place.
	if err := internet.RegisterDialerController(controller); err != nil {
		return err
	}
	systemDialer := &internet.DefaultSystemDialer{}
	internet.UseAlternativeSystemDialer(systemDialer)
	if err := internet.RegisterDialerController(controller); err != nil {
		return err
	}
	internet.UseAlternativeSystemDialer(&windowsProtectedSystemDialer{SystemDialer: systemDialer})
	return nil
}

func init() {
	if os.Getenv("NKR_CORE_RAY_WINDOWS_DISABLE_AUTO_INTERFACE") == "1" {
		log.Println("using NKR_CORE_RAY_WINDOWS_DISABLE_AUTO_INTERFACE")
	} else {
		initRoute()
	}
	//
	getNekorayTunIndex = func() (index int) {
		lock.Lock()
		defer lock.Unlock()
		return int(findTunInterfaceIndexLocked())
	}
}

func initRoute() {
	internet.RegisterListenerController(func(network, address string, conn syscall.RawConn) error {
		var err error
		conn.Control(func(fd uintptr) {
			bindInterfaceIndex := getBindInterfaceIndex(address)
			if bindInterfaceIndex != 0 {
				if err = bindInterface(fd, bindInterfaceIndex, true, true); err != nil {
					log.Println("bind inbound interface", network, address, err)
				}
			}
		})
		return err
	})
	// All setup happens during package initialization, before any core starts.
	if err := installWindowsProtectedSystemDialer(func(network, address string, conn syscall.RawConn) error {
		var err error
		conn.Control(func(fd uintptr) {
			bindInterfaceIndex := getBindInterfaceIndex(address)
			if bindInterfaceIndex != 0 {
				var v4, v6 bool
				// UDP ListenConfig can create a dual-stack socket reported as
				// udp6 even for an IPv4 destination. Protect both families.
				if strings.HasSuffix(network, "6") && !strings.HasPrefix(network, "udp") {
					v4 = false
					v6 = true
				} else {
					v4 = true
					v6 = strings.HasPrefix(network, "udp")
				}
				if err = bindInterface(fd, bindInterfaceIndex, v4, v6); err != nil {
					log.Println("bind outbound interface", network, address, err)
				}
			}
		})
		return err
	}); err != nil {
		log.Println("Windows interface protection kept the existing custom system dialer:", err)
	}
	underlyingNetDialer = &net.Dialer{
		Control: func(network, address string, c syscall.RawConn) error {
			c.Control(func(fd uintptr) {
				bindInterfaceIndex := getBindInterfaceIndex(address)
				if bindInterfaceIndex != 0 {
					var v4, v6 bool
					if strings.HasSuffix(network, "6") {
						v4 = false
						v6 = true
					} else {
						v4 = true
						v6 = false
					}
					if err := bindInterface(fd, bindInterfaceIndex, v4, v6); err != nil {
						log.Println("underlyingNetDialer: bind interface", network, address, err)
					}
				}
			})
			return nil
		},
	}
	underlyingDNSDialContext = dialUpstreamDNS
	tunDirectResolver = &net.Resolver{
		PreferGo: true,
		Dial:     dialUpstreamDNS,
	}
	//
	updateRoutes()
	iphlpapi.RegisterNotifyRouteChange2(func(callerContext uintptr, row uintptr, notificationType uint32) uintptr {
		if routeRefreshPending.CompareAndSwap(false, true) {
			go func() {
				defer routeRefreshPending.Store(false)
				updateRoutes()
			}()
		}
		return 0
	}, false)
}

func updateRoutes() {
	newRoutes, err := iphlpapi.GetRoutes()
	if err != nil {
		log.Println("warning: GetRoutes failed", err)
	}
	newInterfaces, err := net.Interfaces()
	if err != nil {
		log.Println("warning: Interfaces failed", err)
	}
	newAdapters, err := readWindowsAdapters()
	if err != nil {
		log.Println("warning: GetAdaptersAddresses failed", err)
	}

	lock.Lock()
	defer lock.Unlock()
	if newRoutes != nil {
		routes = newRoutes
	}
	if newInterfaces != nil {
		interfaces = newInterfaces
	}
	if newAdapters != nil {
		adapters = newAdapters
	}
}

func readWindowsAdapters() (map[uint32]windowsAdapterInfo, error) {
	var buffer []byte
	size := uint32(15000)
	const flags = windows.GAA_FLAG_INCLUDE_PREFIX | windows.GAA_FLAG_INCLUDE_GATEWAYS
	for {
		buffer = make([]byte, size)
		err := windows.GetAdaptersAddresses(syscall.AF_UNSPEC, flags, 0, (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0])), &size)
		if err == nil {
			if size == 0 {
				return map[uint32]windowsAdapterInfo{}, nil
			}
			break
		}
		if err != windows.ERROR_BUFFER_OVERFLOW || size <= uint32(len(buffer)) {
			return nil, err
		}
	}
	result := make(map[uint32]windowsAdapterInfo)
	for aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0])); aa != nil; aa = aa.Next {
		index := aa.IfIndex
		if index == 0 {
			index = aa.Ipv6IfIndex
		}
		if index == 0 {
			continue
		}
		info := windowsAdapterInfo{
			index:        index,
			friendlyName: windows.UTF16PtrToString(aa.FriendlyName),
			ifType:       aa.IfType,
			operStatus:   aa.OperStatus,
			ipv4Metric:   aa.Ipv4Metric,
			hasGateway:   aa.FirstGatewayAddress != nil,
		}
		for unicast := aa.FirstUnicastAddress; unicast != nil; unicast = unicast.Next {
			addr, ok := sockaddrToAddr(unicast.Address.Sockaddr)
			if !ok {
				continue
			}
			addr = addr.WithZone("").Unmap()
			bits := 128
			if addr.Is4() {
				bits = 32
			}
			prefixLen := int(unicast.OnLinkPrefixLength)
			if prefixLen < 0 || prefixLen > bits {
				prefixLen = bits
			}
			info.unicastPrefixes = append(info.unicastPrefixes, netip.PrefixFrom(addr, prefixLen).Masked())
		}
		for dnsServer := aa.FirstDnsServerAddress; dnsServer != nil; dnsServer = dnsServer.Next {
			addr, ok := sockaddrToAddr(dnsServer.Address.Sockaddr)
			if !ok {
				continue
			}
			addr = addr.Unmap()
			if addr.Is6() {
				raw := addr.As16()
				if raw[0] == 0xfe && raw[1] == 0xc0 {
					continue
				}
			}
			info.dnsServers = append(info.dnsServers, addr)
		}
		result[index] = info
	}
	return result, nil
}

func sockaddrToAddr(raw *syscall.RawSockaddrAny) (netip.Addr, bool) {
	if raw == nil {
		return netip.Addr{}, false
	}
	sockaddr, err := raw.Sockaddr()
	if err != nil {
		return netip.Addr{}, false
	}
	switch value := sockaddr.(type) {
	case *syscall.SockaddrInet4:
		return netip.AddrFrom4(value.Addr), true
	case *syscall.SockaddrInet6:
		addr := netip.AddrFrom16(value.Addr)
		if value.ZoneId != 0 {
			addr = addr.WithZone(strconv.FormatUint(uint64(value.ZoneId), 10))
		}
		return addr, true
	default:
		return netip.Addr{}, false
	}
}

func findTunInterfaceIndexLocked() uint32 {
	for _, intf := range interfaces {
		if intf.Name == nekorayTunName && intf.Index != 0 {
			return uint32(intf.Index)
		}
	}
	for _, adapter := range adapters {
		if adapter.friendlyName == nekorayTunName && adapter.index != 0 {
			return adapter.index
		}
	}
	return 0
}

func isUsableUpstreamLocked(ifIndex uint32, tunIndex uint32, ifaceByIndex map[uint32]net.Interface) bool {
	if ifIndex == 0 || ifIndex == tunIndex {
		return false
	}
	if adapter, ok := adapters[ifIndex]; ok {
		if adapter.friendlyName == nekorayTunName {
			return false
		}
		if adapter.operStatus != windows.IfOperStatusUp {
			return false
		}
		if adapter.ifType == ifTypePropVirtual || adapter.ifType == windows.IF_TYPE_SOFTWARE_LOOPBACK || adapter.ifType == windows.IF_TYPE_TUNNEL {
			return false
		}
	}
	if intf, ok := ifaceByIndex[ifIndex]; ok {
		if intf.Name == nekorayTunName {
			return false
		}
		if intf.Flags&net.FlagLoopback != 0 || intf.Flags&net.FlagUp == 0 {
			return false
		}
	}
	return true
}

func selectBindInterfaceIndexLocked(tunIndex uint32) uint32 {
	if tunIndex == 0 {
		return 0
	}
	ifaceByIndex := make(map[uint32]net.Interface, len(interfaces))
	for _, intf := range interfaces {
		if intf.Index != 0 {
			ifaceByIndex[uint32(intf.Index)] = intf
		}
	}

	var bestNetMgmtIndex uint32
	bestNetMgmtMetric := ^uint64(0)
	var bestOtherIndex uint32
	bestOtherMetric := ^uint64(0)

	for _, route := range routes {
		if route.ForwardType != 4 {
			continue
		}
		if !route.GetForwardDest().IsUnspecified() || !route.GetForwardMask().IsUnspecified() {
			continue
		}
		if !isUsableUpstreamLocked(route.ForwardIfIndex, tunIndex, ifaceByIndex) {
			continue
		}
		metric := uint64(route.ForwardMetric1)
		if adapter, ok := adapters[route.ForwardIfIndex]; ok {
			metric += uint64(adapter.ipv4Metric)
		}
		if route.ForwardProto == 3 {
			if bestNetMgmtIndex == 0 || metric < bestNetMgmtMetric {
				bestNetMgmtIndex = route.ForwardIfIndex
				bestNetMgmtMetric = metric
			}
		} else if bestOtherIndex == 0 || metric < bestOtherMetric {
			bestOtherIndex = route.ForwardIfIndex
			bestOtherMetric = metric
		}
	}
	if bestNetMgmtIndex != 0 {
		return bestNetMgmtIndex
	}
	if bestOtherIndex != 0 {
		return bestOtherIndex
	}

	var fallbackAdapterIndex uint32
	fallbackAdapterMetric := ^uint32(0)
	for ifIndex, adapter := range adapters {
		if !adapter.hasGateway || !isUsableUpstreamLocked(ifIndex, tunIndex, ifaceByIndex) {
			continue
		}
		if fallbackAdapterIndex == 0 || adapter.ipv4Metric < fallbackAdapterMetric {
			fallbackAdapterIndex = ifIndex
			fallbackAdapterMetric = adapter.ipv4Metric
		}
	}
	if fallbackAdapterIndex != 0 {
		return fallbackAdapterIndex
	}

	for _, intf := range interfaces {
		if isUsableUpstreamLocked(uint32(intf.Index), tunIndex, ifaceByIndex) {
			return uint32(intf.Index)
		}
	}
	return 0
}

func isTunDNSAddressLocked(addr netip.Addr, tunIndex uint32) bool {
	if !addr.IsValid() || tunIndex == 0 {
		return false
	}
	plain := addr.WithZone("").Unmap()
	if adapter, ok := adapters[tunIndex]; ok {
		for _, server := range adapter.dnsServers {
			if server.WithZone("").Unmap() == plain {
				return true
			}
		}
		for _, prefix := range adapter.unicastPrefixes {
			if prefix.Contains(plain) {
				return true
			}
		}
	}
	if defaultTunIPv4Prefix.Contains(plain) {
		return true
	}
	if defaultTunIPv6Prefix.Contains(plain) {
		return true
	}
	return false
}

func upstreamDNSServersLocked(tunIndex uint32) []netip.Addr {
	ifaceByIndex := make(map[uint32]net.Interface, len(interfaces))
	for _, intf := range interfaces {
		if intf.Index != 0 {
			ifaceByIndex[uint32(intf.Index)] = intf
		}
	}
	preferredIndex := selectBindInterfaceIndexLocked(tunIndex)
	var candidates []windowsAdapterInfo
	if preferred, ok := adapters[preferredIndex]; ok && isUsableUpstreamLocked(preferredIndex, tunIndex, ifaceByIndex) {
		candidates = append(candidates, preferred)
	}
	var others []windowsAdapterInfo
	for ifIndex, adapter := range adapters {
		if ifIndex == preferredIndex || !adapter.hasGateway || !isUsableUpstreamLocked(ifIndex, tunIndex, ifaceByIndex) {
			continue
		}
		others = append(others, adapter)
	}
	slices.SortFunc(others, func(a, b windowsAdapterInfo) int {
		if a.ipv4Metric < b.ipv4Metric {
			return -1
		}
		if a.ipv4Metric > b.ipv4Metric {
			return 1
		}
		if a.index < b.index {
			return -1
		}
		if a.index > b.index {
			return 1
		}
		return 0
	})
	candidates = append(candidates, others...)

	var v4Servers, v6GlobalServers, v6LinkLocalServers []netip.Addr
	seen := make(map[string]bool)
	for _, adapter := range candidates {
		for _, server := range adapter.dnsServers {
			if !server.IsValid() || server.IsLoopback() || isTunDNSAddressLocked(server, tunIndex) {
				continue
			}
			key := server.String()
			if seen[key] {
				continue
			}
			seen[key] = true
			if server.Is4() {
				v4Servers = append(v4Servers, server)
			} else if server.IsLinkLocalUnicast() || server.IsLinkLocalMulticast() {
				v6LinkLocalServers = append(v6LinkLocalServers, server)
			} else {
				v6GlobalServers = append(v6GlobalServers, server)
			}
		}
	}
	servers := make([]netip.Addr, 0, len(v4Servers)+len(v6GlobalServers)+len(v6LinkLocalServers))
	servers = append(servers, v4Servers...)
	servers = append(servers, v6GlobalServers...)
	servers = append(servers, v6LinkLocalServers...)
	return servers
}

func selectUpstreamDNSServer(network string, servers []netip.Addr) (string, netip.Addr) {
	if strings.HasSuffix(network, "4") {
		for _, server := range servers {
			if server.Is4() {
				return network, server
			}
		}
		return strings.TrimSuffix(network, "4"), servers[0]
	}
	if strings.HasSuffix(network, "6") {
		for _, server := range servers {
			if server.Is6() {
				return network, server
			}
		}
		return strings.TrimSuffix(network, "6"), servers[0]
	}
	return network, servers[0]
}

func dialUpstreamDNS(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err == nil {
		addr, parseErr := netip.ParseAddr(host)
		lock.Lock()
		tunIndex := findTunInterfaceIndexLocked()
		rewrite := parseErr == nil && isTunDNSAddressLocked(addr, tunIndex)
		var upstreamServers []netip.Addr
		if rewrite {
			upstreamServers = upstreamDNSServersLocked(tunIndex)
		}
		lock.Unlock()
		if rewrite {
			if len(upstreamServers) == 0 {
				return nil, fmt.Errorf("no upstream DNS server available outside %s", nekorayTunName)
			}
			var selected netip.Addr
			network, selected = selectUpstreamDNSServer(network, upstreamServers)
			address = net.JoinHostPort(selected.String(), port)
		}
	}
	if underlyingNetDialer != nil {
		return underlyingNetDialer.DialContext(ctx, network, address)
	}
	var fallback net.Dialer
	return fallback.DialContext(ctx, network, address)
}

func getBindInterfaceIndex(address string) uint32 {
	host, _, _ := net.SplitHostPort(address)
	if net.ParseIP(host).IsLoopback() {
		return 0
	}

	lock.Lock()
	defer lock.Unlock()

	if interfaces == nil && adapters == nil {
		log.Println("warning: no interfaces info")
		return 0
	}

	tunIndex := findTunInterfaceIndexLocked()
	if tunIndex == 0 {
		return 0
	}
	return selectBindInterfaceIndexLocked(tunIndex)
}

const (
	IP_UNICAST_IF   = 31 // nolint: golint,stylecheck
	IPV6_UNICAST_IF = 31 // nolint: golint,stylecheck
)

func bindInterface(fd uintptr, interfaceIndex uint32, v4, v6 bool) error {
	if v4 {
		/* MSDN says for IPv4 this needs to be in net byte order, so that it's like an IP address with leading zeros. */
		bytes := make([]byte, 4)
		binary.BigEndian.PutUint32(bytes, interfaceIndex)
		interfaceIndex_v4 := *(*uint32)(unsafe.Pointer(&bytes[0]))

		if err := syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IP, IP_UNICAST_IF, int(interfaceIndex_v4)); err != nil {
			return err
		}
	}

	if v6 {
		if err := syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IPV6, IPV6_UNICAST_IF, int(interfaceIndex)); err != nil {
			return err
		}
	}

	return nil
}
