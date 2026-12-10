package networking

import (
	"net"
	"testing"
)

func TestClassifyAddrs(t *testing.T) {
	mk := func(cidr string) net.Addr {
		ip, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		return &net.IPNet{IP: ip, Mask: ipNet.Mask}
	}

	addrs := []net.Addr{
		mk("127.0.0.1/8"),     // loopback -> excluded
		mk("169.254.10.2/16"), // link-local -> excluded
		mk("10.10.0.5/24"),    // private v4
		mk("172.17.0.2/16"),   // private v4
		mk("fe80::42/64"),     // link-local v6 -> excluded
		mk("fd00::5/8"),       // private v6
	}
	v4, v6 := classifyAddrs(addrs)
	if len(v4) != 2 {
		t.Fatalf("v4 = %v, want 2 entries", v4)
	}
	if len(v6) != 1 {
		t.Fatalf("v6 = %v, want 1 entry", v6)
	}
	if v4[0] != "10.10.0.5" || v4[1] != "172.17.0.2" {
		t.Fatalf("v4 = %v", v4)
	}
}

func TestSystemInfoBasic(t *testing.T) {
	info := GetSystemInfo()
	if info.OS == "" || info.Arch == "" {
		t.Fatalf("system info incomplete: %+v", info)
	}
}
