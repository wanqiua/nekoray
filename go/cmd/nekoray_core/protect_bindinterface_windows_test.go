package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/matsuridayo/libneko/iphlpapi"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/transport/internet"
	"golang.org/x/sys/windows"
)

// Only the wrapper's in-memory route snapshot changes. No TUN, route, DNS or
// adapter settings are created or modified, and all traffic stays on loopback.
func syntheticTunRoute(t *testing.T) uint32 {
	t.Helper()
	if os.Getenv("NKR_CORE_RAY_WINDOWS_DISABLE_AUTO_INTERFACE") == "1" {
		t.Skip("Windows interface protection is disabled in this process")
	}
	available, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	var upstream net.Interface
	for _, candidate := range available {
		if candidate.Flags&net.FlagUp == 0 || candidate.Flags&net.FlagLoopback != 0 || candidate.Name == "nekoray-tun" {
			continue
		}
		addresses, err := candidate.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			ip, _, err := net.ParseCIDR(address.String())
			if err == nil && ip.To4() != nil && !ip.IsLoopback() {
				upstream = candidate
				break
			}
		}
		if upstream.Index != 0 {
			break
		}
	}
	if upstream.Index == 0 {
		t.Skip("no active non-loopback IPv4 interface is available for the socket-only binding check")
	}
	lock.Lock()
	savedInterfaces, savedRoutes, savedAdapters := interfaces, routes, adapters
	interfaces = []net.Interface{{Index: 0x3fffffff, Name: "nekoray-tun"}, upstream}
	routes = []iphlpapi.RouteRow{{ForwardIfIndex: uint32(upstream.Index), ForwardType: 4, ForwardProto: 3}}
	adapters = nil
	lock.Unlock()
	t.Cleanup(func() {
		lock.Lock()
		interfaces, routes, adapters = savedInterfaces, savedRoutes, savedAdapters
		lock.Unlock()
	})
	if got := getBindInterfaceIndex("203.0.113.33:19090"); got != uint32(upstream.Index) {
		t.Fatalf("synthetic route selection returned %d, want %d", got, upstream.Index)
	}
	return uint32(upstream.Index)
}

func TestWindowsProtectedUDPLoopback(t *testing.T) {
	syntheticTunRoute(t)
	for _, address := range []string{"127.0.0.1", "::1"} {
		t.Run(address, func(t *testing.T) {
			peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(address)})
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			peer.SetDeadline(time.Now().Add(2 * time.Second))
			port := peer.LocalAddr().(*net.UDPAddr).Port
			destination := xnet.UDPDestination(xnet.ParseAddress(address), xnet.Port(port))
			connection, err := internet.DialSystem(context.Background(), destination, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			connection.SetDeadline(time.Now().Add(2 * time.Second))
			payload := []byte("protected-loopback-udp")
			if _, err := connection.Write(payload); err != nil {
				t.Fatalf("UDP to loopback while interface protection is active: %v", err)
			}
			buffer := make([]byte, 128)
			count, source, err := peer.ReadFromUDP(buffer)
			if err != nil || !bytes.Equal(buffer[:count], payload) {
				t.Fatalf("loopback peer receive: bytes=%d error=%v", count, err)
			}
			if !source.IP.IsLoopback() {
				t.Fatalf("loopback request used a non-loopback source: %s", source)
			}
			if _, err := peer.WriteToUDP(payload, source); err != nil {
				t.Fatal(err)
			}
			count, err = connection.Read(buffer)
			if err != nil || !bytes.Equal(buffer[:count], payload) {
				t.Fatalf("loopback UDP reply: bytes=%d error=%v", count, err)
			}
		})
	}
}

func TestWindowsProtectedUDPStillBindsNonLoopback(t *testing.T) {
	upstream := syntheticTunRoute(t)
	for _, address := range []string{"203.0.113.33", "2001:db8::33"} {
		t.Run(address, func(t *testing.T) {
			// Creating this unconnected socket sends no packet to the reserved
			// address. Read back both Windows interface options before closing.
			// Exercise the installed dialer: modern Xray routes UDP through
			// dialer controllers, rather than the global listener controllers.
			connection, err := internet.DialSystem(context.Background(), xnet.UDPDestination(xnet.ParseAddress(address), 19090), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			packet, ok := connection.(*internet.PacketConnWrapper)
			if !ok {
				t.Fatalf("expected an unconnected UDP socket, got %T", connection)
			}
			udp, ok := packet.PacketConn.(*net.UDPConn)
			if !ok {
				t.Fatalf("expected a system UDP socket, got %T", packet.PacketConn)
			}
			raw, err := udp.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			var v4, v6 int
			var v4Error, v6Error error
			if err := raw.Control(func(fd uintptr) {
				v4, v4Error = windows.GetsockoptInt(windows.Handle(fd), syscall.IPPROTO_IP, IP_UNICAST_IF)
				v6, v6Error = windows.GetsockoptInt(windows.Handle(fd), syscall.IPPROTO_IPV6, IPV6_UNICAST_IF)
			}); err != nil {
				t.Fatal(err)
			}
			// Windows returns IP_UNICAST_IF in host byte order even though
			// setting its IPv4 value requires network byte order.
			if v4Error != nil || v6Error != nil || uint32(v4) != upstream || uint32(v6) != upstream {
				t.Fatalf("UDP interface protection changed: ipv4=%d (%v) ipv6=%d (%v), want index %d", v4, v4Error, v6, v6Error, upstream)
			}
		})
	}
}

type recordingSystemDialer struct {
	source      xnet.Address
	destination xnet.Destination
	options     *internet.SocketConfig
	calls       int
	error       error
}

func (d *recordingSystemDialer) DestIpAddress() net.IP { return nil }

func (d *recordingSystemDialer) Dial(_ context.Context, source xnet.Address, destination xnet.Destination, options *internet.SocketConfig) (net.Conn, error) {
	d.source, d.destination, d.options = source, destination, options
	d.calls++
	return nil, d.error
}

func TestWindowsProtectedDialerPreservesExplicitSettings(t *testing.T) {
	for _, test := range []struct {
		name        string
		source      xnet.Address
		destination xnet.Destination
		options     *internet.SocketConfig
	}{
		{"sendThrough", xnet.ParseAddress("192.0.2.44"), xnet.UDPDestination(xnet.LocalHostIP, 19090), &internet.SocketConfig{TcpKeepAliveIdle: 30}},
		{"sendThroughIPv6", xnet.ParseAddress("2001:db8::44"), xnet.UDPDestination(xnet.LocalHostIPv6, 19090), &internet.SocketConfig{TcpKeepAliveIdle: 30}},
		{"socketBind", xnet.AnyIP, xnet.UDPDestination(xnet.LocalHostIP, 19090), &internet.SocketConfig{BindAddress: []byte{192, 0, 2, 45}, BindPort: 19091}},
		{"tcp", xnet.AnyIP, xnet.TCPDestination(xnet.LocalHostIP, 19090), &internet.SocketConfig{TcpKeepAliveIdle: 30}},
		{"nonLoopback", nil, xnet.UDPDestination(xnet.ParseAddress("203.0.113.33"), 19090), &internet.SocketConfig{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			sentinel := errors.New("delegate result")
			delegate := &recordingSystemDialer{error: sentinel}
			dialer := &windowsProtectedSystemDialer{SystemDialer: delegate}
			_, err := dialer.Dial(context.Background(), test.source, test.destination, test.options)
			if !errors.Is(err, sentinel) || delegate.calls != 1 || delegate.source != test.source || delegate.destination != test.destination || delegate.options != test.options {
				t.Fatal("explicit source, destination, socket options or delegate result changed")
			}
		})
	}
}

func TestWindowsProtectionHonorsExistingDialerAndDisableOption(t *testing.T) {
	for _, mode := range []string{"custom", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWindowsProtectionProcessHelper$", "-test.v")
			command.Dir = t.TempDir()
			disabled := "0"
			if mode == "disabled" {
				disabled = "1"
			}
			command.Env = append(os.Environ(), "NEKORAY_BINDING_TEST_HELPER="+mode, "NKR_CORE_RAY_WINDOWS_DISABLE_AUTO_INTERFACE="+disabled)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("isolated %s option check: %v\n%s", mode, err, output)
			}
		})
	}
}

func TestWindowsProtectionProcessHelper(t *testing.T) {
	controller := func(string, string, syscall.RawConn) error { return nil }
	switch os.Getenv("NEKORAY_BINDING_TEST_HELPER") {
	case "disabled":
		if underlyingNetDialer != nil {
			t.Fatal("disabled interface protection still replaced the DNS dialer")
		}
		if underlyingDNSDialContext != nil || tunDirectResolver != nil {
			t.Fatal("disabled interface protection still installed TUN DNS helpers")
		}
		if err := internet.RegisterDialerController(controller); err != nil {
			t.Fatalf("disabled interface protection still replaced the default system dialer: %v", err)
		}
	case "custom":
		delegate := &recordingSystemDialer{error: errors.New("custom dialer")}
		internet.UseAlternativeSystemDialer(delegate)
		if err := installWindowsProtectedSystemDialer(controller); err == nil {
			t.Fatal("installing protection over a custom dialer was not rejected")
		}
		_, err := internet.DialSystem(context.Background(), xnet.UDPDestination(xnet.LocalHostIP, 19090), nil)
		if !errors.Is(err, delegate.error) || delegate.calls != 1 {
			t.Fatal("the existing custom system dialer was replaced")
		}
	}
}

func saveWindowsNetworkState(t *testing.T) {
	t.Helper()
	lock.Lock()
	savedInterfaces, savedRoutes, savedAdapters := interfaces, routes, adapters
	lock.Unlock()
	t.Cleanup(func() {
		lock.Lock()
		interfaces, routes, adapters = savedInterfaces, savedRoutes, savedAdapters
		lock.Unlock()
	})
}

func TestWindowsRouteSelectionSkipsTunAndUnusableAdapters(t *testing.T) {
	saveWindowsNetworkState(t)

	const (
		tunIdx      = 40
		downIdx     = 10
		virtualIdx  = 11
		tunnelIdx   = 12
		wifiIdx     = 15
		ethernetIdx = 21
	)

	lock.Lock()
	interfaces = []net.Interface{
		{Index: downIdx, Name: "DownNIC", Flags: 0},
		{Index: virtualIdx, Name: "OtherWintun", Flags: net.FlagUp},
		{Index: tunnelIdx, Name: "TunnelNIC", Flags: net.FlagUp},
		{Index: wifiIdx, Name: "Wi-Fi", Flags: net.FlagUp},
		{Index: ethernetIdx, Name: "Ethernet", Flags: net.FlagUp},
		{Index: tunIdx, Name: nekorayTunName, Flags: net.FlagUp},
	}
	adapters = map[uint32]windowsAdapterInfo{
		downIdx: {
			index: downIdx, friendlyName: "DownNIC", ifType: windows.IF_TYPE_ETHERNET_CSMACD,
			operStatus: windows.IfOperStatusDown, ipv4Metric: 1, hasGateway: true,
		},
		virtualIdx: {
			index: virtualIdx, friendlyName: "OtherWintun", ifType: ifTypePropVirtual,
			operStatus: windows.IfOperStatusUp, ipv4Metric: 0, hasGateway: true,
		},
		tunnelIdx: {
			index: tunnelIdx, friendlyName: "TunnelNIC", ifType: windows.IF_TYPE_TUNNEL,
			operStatus: windows.IfOperStatusUp, ipv4Metric: 0, hasGateway: true,
		},
		wifiIdx: {
			index: wifiIdx, friendlyName: "Wi-Fi", ifType: windows.IF_TYPE_IEEE80211,
			operStatus: windows.IfOperStatusUp, ipv4Metric: 35, hasGateway: true,
		},
		ethernetIdx: {
			index: ethernetIdx, friendlyName: "Ethernet", ifType: windows.IF_TYPE_ETHERNET_CSMACD,
			operStatus: windows.IfOperStatusUp, ipv4Metric: 15, hasGateway: true,
		},
		tunIdx: {
			index: tunIdx, friendlyName: nekorayTunName, ifType: ifTypePropVirtual,
			operStatus: windows.IfOperStatusUp, ipv4Metric: 0, hasGateway: true,
		},
	}
	routes = []iphlpapi.RouteRow{
		{ForwardIfIndex: tunIdx, ForwardType: 4, ForwardProto: 3, ForwardMetric1: 0},
		{ForwardIfIndex: downIdx, ForwardType: 4, ForwardProto: 3, ForwardMetric1: 0},
		{ForwardIfIndex: virtualIdx, ForwardType: 4, ForwardProto: 3, ForwardMetric1: 0},
		{ForwardIfIndex: tunnelIdx, ForwardType: 4, ForwardProto: 3, ForwardMetric1: 0},
		{ForwardIfIndex: wifiIdx, ForwardType: 4, ForwardProto: 3, ForwardMetric1: 20},
		{ForwardIfIndex: ethernetIdx, ForwardType: 4, ForwardProto: 3, ForwardMetric1: 25},
	}
	lock.Unlock()

	if got := getNekorayTunIndex(); got != tunIdx {
		t.Fatalf("getNekorayTunIndex() = %d, want %d", got, tunIdx)
	}
	if got := getBindInterfaceIndex("1.1.1.1:443"); got != ethernetIdx {
		t.Fatalf("getBindInterfaceIndex() = %d, want %d", got, ethernetIdx)
	}
	if got := getBindInterfaceIndex("127.0.0.1:1080"); got != 0 {
		t.Fatalf("loopback IPv4 bind index = %d, want 0", got)
	}
	if got := getBindInterfaceIndex("[::1]:1080"); got != 0 {
		t.Fatalf("loopback IPv6 bind index = %d, want 0", got)
	}
}

func TestWindowsUpstreamDNSSelectionAndRewrite(t *testing.T) {
	if os.Getenv("NKR_CORE_RAY_WINDOWS_DISABLE_AUTO_INTERFACE") == "1" {
		t.Skip("Windows interface protection is disabled in this process")
	}
	upstream := syntheticTunRoute(t)
	const tunIdx = 0x3fffffff

	lock.Lock()
	adapters = map[uint32]windowsAdapterInfo{
		tunIdx: {
			index:        tunIdx,
			friendlyName: nekorayTunName,
			ifType:       ifTypePropVirtual,
			operStatus:   windows.IfOperStatusUp,
			ipv4Metric:   0,
			hasGateway:   true,
			dnsServers: []netip.Addr{
				netip.MustParseAddr("172.19.0.2"),
				netip.MustParseAddr("fdfe:dcba:9876::2"),
			},
			unicastPrefixes: []netip.Prefix{
				netip.MustParsePrefix("172.19.0.0/28"),
			},
		},
		upstream: {
			index:        upstream,
			friendlyName: "Ethernet",
			ifType:       windows.IF_TYPE_ETHERNET_CSMACD,
			operStatus:   windows.IfOperStatusUp,
			ipv4Metric:   10,
			hasGateway:   true,
			dnsServers: []netip.Addr{
				netip.MustParseAddr("fe80::1%21"),
				netip.MustParseAddr("2001:db8::53"),
				netip.MustParseAddr("127.0.0.1"),
				netip.MustParseAddr("172.19.0.2"),
				netip.MustParseAddr("203.0.113.53"),
			},
		},
	}
	if !isTunDNSAddressLocked(netip.MustParseAddr("172.19.0.2"), tunIdx) {
		lock.Unlock()
		t.Fatal("expected 172.19.0.2 to be recognized as TUN DNS")
	}
	if !isTunDNSAddressLocked(netip.MustParseAddr("fdfe:dcba:9876::2"), tunIdx) {
		lock.Unlock()
		t.Fatal("expected fdfe:dcba:9876::2 to be recognized as TUN DNS")
	}
	if isTunDNSAddressLocked(netip.MustParseAddr("203.0.113.53"), tunIdx) {
		lock.Unlock()
		t.Fatal("unexpectedly classified upstream DNS 203.0.113.53 as TUN DNS")
	}
	servers := upstreamDNSServersLocked(tunIdx)
	lock.Unlock()

	wantOrder := []string{"203.0.113.53", "2001:db8::53", "fe80::1%21"}
	if len(servers) != len(wantOrder) {
		t.Fatalf("upstreamDNSServersLocked() = %v, want %v", servers, wantOrder)
	}
	for idx, want := range wantOrder {
		if servers[idx].String() != want {
			t.Fatalf("upstreamDNSServersLocked()[%d] = %s, want %s", idx, servers[idx], want)
		}
	}

	if gotNet, gotAddr := selectUpstreamDNSServer("udp6", servers); gotNet != "udp6" || gotAddr.String() != "2001:db8::53" {
		t.Fatalf("selectUpstreamDNSServer(udp6) = (%s, %s), want (udp6, 2001:db8::53)", gotNet, gotAddr)
	}
	if gotNet, gotAddr := selectUpstreamDNSServer("udp6", servers[:1]); gotNet != "udp" || gotAddr.String() != "203.0.113.53" {
		t.Fatalf("selectUpstreamDNSServer(udp6, ipv4-only) = (%s, %s), want (udp, 203.0.113.53)", gotNet, gotAddr)
	}

	conn, err := dialUpstreamDNS(context.Background(), "udp", "172.19.0.2:53")
	if err != nil {
		t.Fatalf("dialUpstreamDNS(172.19.0.2:53) failed: %v", err)
	}
	defer conn.Close()
	if got := conn.RemoteAddr().String(); got != "203.0.113.53:53" {
		t.Fatalf("dialUpstreamDNS rewrote remote address to %s, want 203.0.113.53:53", got)
	}

	lock.Lock()
	adapter := adapters[upstream]
	adapter.dnsServers = nil
	adapters[upstream] = adapter
	lock.Unlock()
	if conn, err := dialUpstreamDNS(context.Background(), "udp", "172.19.0.2:53"); err == nil {
		conn.Close()
		t.Fatal("expected error when no upstream DNS server is available outside TUN")
	}
}

func startMockDNSServer(t *testing.T, answers map[string][]net.IP) (string, *int) {
	t.Helper()
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.Close() })
	var queries int
	go func() {
		buf := make([]byte, 512)
		for {
			count, peer, err := socket.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if count < 12 {
				continue
			}
			queries++
			pos := 12
			var labels []string
			for pos < count {
				labelLen := int(buf[pos])
				pos++
				if labelLen == 0 {
					break
				}
				if pos+labelLen > count {
					pos = count
					break
				}
				labels = append(labels, string(buf[pos:pos+labelLen]))
				pos += labelLen
			}
			if pos+4 > count {
				continue
			}
			qtype := binary.BigEndian.Uint16(buf[pos : pos+2])
			qend := pos + 4
			name := strings.ToLower(strings.Join(labels, "."))

			var matched []net.IP
			for _, ip := range answers[name] {
				if qtype == 1 && ip.To4() != nil {
					matched = append(matched, ip.To4())
				} else if qtype == 28 && ip.To4() == nil && ip.To16() != nil {
					matched = append(matched, ip.To16())
				}
			}

			resp := make([]byte, 0, qend+len(matched)*28)
			resp = append(resp, buf[:qend]...)
			resp[2] = 0x81
			resp[3] = 0x80
			binary.BigEndian.PutUint16(resp[6:8], uint16(len(matched)))
			binary.BigEndian.PutUint16(resp[8:10], 0)
			binary.BigEndian.PutUint16(resp[10:12], 0)
			for _, ip := range matched {
				resp = append(resp, 0xc0, 0x0c)
				if len(ip) == 4 {
					resp = append(resp, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3c, 0x00, 0x04)
				} else {
					resp = append(resp, 0x00, 0x1c, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3c, 0x00, 0x10)
				}
				resp = append(resp, ip...)
			}
			_, _ = socket.WriteToUDP(resp, peer)
		}
	}()
	return socket.LocalAddr().String(), &queries
}

type multiCallRecordingDialer struct {
	destinations []xnet.Destination
	failFirst    int
	err          error
}

func (dialer *multiCallRecordingDialer) DestIpAddress() net.IP { return nil }

func (dialer *multiCallRecordingDialer) Dial(_ context.Context, _ xnet.Address, destination xnet.Destination, _ *internet.SocketConfig) (net.Conn, error) {
	dialer.destinations = append(dialer.destinations, destination)
	if len(dialer.destinations) <= dialer.failFirst {
		return nil, dialer.err
	}
	client, server := net.Pipe()
	server.Close()
	return client, nil
}

func TestWindowsProtectedDialerResolvesDomainViaTunDirectResolver(t *testing.T) {
	saveWindowsNetworkState(t)
	lock.Lock()
	interfaces = []net.Interface{{Index: 40, Name: nekorayTunName, Flags: net.FlagUp}}
	routes = nil
	adapters = nil
	lock.Unlock()

	dnsAddr, queries := startMockDNSServer(t, map[string][]net.IP{
		"proxy.example.test": {
			net.ParseIP("198.51.100.10"),
			net.ParseIP("198.51.100.20"),
		},
	})

	savedResolver := tunDirectResolver
	tunDirectResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
			var localDialer net.Dialer
			return localDialer.DialContext(ctx, "udp4", dnsAddr)
		},
	}
	t.Cleanup(func() { tunDirectResolver = savedResolver })

	delegate := &multiCallRecordingDialer{failFirst: 1, err: errors.New("first IP unreachable")}
	dialer := &windowsProtectedSystemDialer{SystemDialer: delegate}

	conn, err := dialer.Dial(context.Background(), nil, xnet.TCPDestination(xnet.DomainAddress("proxy.example.test"), 443), nil)
	if err != nil {
		t.Fatalf("Dial(domain) failed: %v", err)
	}
	conn.Close()

	if *queries == 0 {
		t.Fatal("expected tunDirectResolver mock DNS server to be queried")
	}
	if len(delegate.destinations) != 2 {
		t.Fatalf("expected TCP dial fallback across 2 resolved IPs, got %d (%v)", len(delegate.destinations), delegate.destinations)
	}
	if delegate.destinations[0].Address.String() != "198.51.100.10" || delegate.destinations[1].Address.String() != "198.51.100.20" {
		t.Fatalf("unexpected resolved dial targets: %v", delegate.destinations)
	}

	beforeQueries := *queries
	localhostDelegate := &recordingSystemDialer{error: errors.New("localhost delegate")}
	localhostDialer := &windowsProtectedSystemDialer{SystemDialer: localhostDelegate}
	_, err = localhostDialer.Dial(context.Background(), nil, xnet.TCPDestination(xnet.DomainAddress("localhost"), 1080), nil)
	if !errors.Is(err, localhostDelegate.error) || localhostDelegate.calls != 1 || !localhostDelegate.destination.Address.Family().IsDomain() {
		t.Fatalf("expected localhost to pass directly to delegate, got calls=%d dest=%v err=%v", localhostDelegate.calls, localhostDelegate.destination, err)
	}
	if *queries != beforeQueries {
		t.Fatal("localhost unexpectedly triggered tunDirectResolver DNS lookup")
	}
}
