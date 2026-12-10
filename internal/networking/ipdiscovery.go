// Package networking discovers the runner's IP addresses and system facts.
// It distinguishes the machine's own addresses from externally reachable
// tunnel endpoints, which the connectivity manager reports separately.
package networking

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"
)

// AddressGroups holds the discovered addresses of the runner machine.
type AddressGroups struct {
	PrivateIPv4 []string `json:"private_ipv4"`
	PrivateIPv6 []string `json:"private_ipv6"`
	PublicIPv4  string   `json:"public_ipv4,omitempty"`
	PublicIPv6  string   `json:"public_ipv6,omitempty"`
}

// IMDSInfo holds a minimal subset of Azure Instance Metadata Service data,
// present only when the machine runs on Azure (GitHub-hosted runners do).
type IMDSInfo struct {
	VMID             string `json:"vmId,omitempty"`
	Location         string `json:"location,omitempty"`
	Environment      string `json:"azEnvironment,omitempty"`
	PublicIPAddress  string `json:"publicIpAddress,omitempty"`
	PrivateIPAddress string `json:"privateIpAddress,omitempty"`
	SKU              string `json:"sku,omitempty"`
	OSType           string `json:"osType,omitempty"`
}

const (
	defaultPublicIPv4URL = "https://api.ipify.org"
	defaultPublicIPv6URL = "https://api64.ipify.org"
	azureIMDSEndpoint    = "http://169.254.169.254/metadata/instance?api-version=2021-02-01"
)

// classifyAddrs filters interface addresses into private IPv4/IPv6 groups.
// Loopback and link-local addresses are excluded.
func classifyAddrs(addrs []net.Addr) (v4, v6 []string) {
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipNet.IP
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			continue
		}
		if v4addr := ip.To4(); v4addr != nil {
			v4 = append(v4, v4addr.String())
		} else if v6addr := ip.To16(); v6addr != nil {
			v6 = append(v6, ip.String())
		}
	}
	return v4, v6
}

// PrivateAddresses enumerates non-loopback addresses of all interfaces.
func PrivateAddresses() AddressGroups {
	var groups AddressGroups
	ifaces, err := net.Interfaces()
	if err != nil {
		return groups
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		v4, v6 := classifyAddrs(addrs)
		groups.PrivateIPv4 = append(groups.PrivateIPv4, v4...)
		groups.PrivateIPv6 = append(groups.PrivateIPv6, v6...)
	}
	return groups
}

// fetchIP fetches the machine's public address from an echo service.
func fetchIP(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ip echo %s returned %d", url, resp.StatusCode)
	}
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	ip := strings.TrimSpace(string(buf[:n]))
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("ip echo %s returned invalid IP %q", url, ip)
	}
	return ip, nil
}

// PublicAddresses discovers the public IPv4/IPv6 egress addresses. These are
// NOT necessarily reachable for inbound connections (GitHub-hosted runners are
// NAT'd); callers must not use them as MCP endpoints.
func PublicAddresses(ctx context.Context, timeout time.Duration) AddressGroups {
	var groups AddressGroups
	client := &http.Client{Timeout: timeout}
	v4ctx, v4cancel := context.WithTimeout(ctx, timeout)
	defer v4cancel()
	if ip, err := fetchIP(v4ctx, client, defaultPublicIPv4URL); err == nil && net.ParseIP(ip).To4() != nil {
		groups.PublicIPv4 = ip
	}
	v6ctx, v6cancel := context.WithTimeout(ctx, timeout)
	defer v6cancel()
	if ip, err := fetchIP(v6ctx, client, defaultPublicIPv6URL); err == nil && strings.Contains(ip, ":") {
		groups.PublicIPv6 = ip
	}
	return groups
}

// ProbeAzureIMDS queries the Azure Instance Metadata Service. It fails fast
// (short timeout) on machines that are not Azure VMs.
func ProbeAzureIMDS(ctx context.Context, timeout time.Duration) (*IMDSInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, azureIMDSEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Metadata", "true")
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("IMDS unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("IMDS returned %d", resp.StatusCode)
	}
	var info IMDSInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, fmt.Errorf("decode IMDS: %w", err)
	}
	return &info, nil
}

// SystemInfo describes the host.
type SystemInfo struct {
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	Hostname   string `json:"hostname"`
	GoVersion  string `json:"go_version"`
	CPUs       int    `json:"cpus"`
	GoMaxProcs int    `json:"go_max_procs"`
}

// GetSystemInfo collects static host facts.
func GetSystemInfo() SystemInfo {
	name, err := os.Hostname()
	if err != nil {
		name = ""
	}
	return SystemInfo{
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		Hostname:   name,
		GoVersion:  runtime.Version(),
		CPUs:       runtime.NumCPU(),
		GoMaxProcs: runtime.GOMAXPROCS(0),
	}
}
