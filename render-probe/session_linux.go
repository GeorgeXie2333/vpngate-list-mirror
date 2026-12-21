package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const openVPNBudget = 15 * time.Second
const socksAddress = "127.0.0.1:1080"

type sessionResult struct {
	status, stage string
	attempted     bool
	connectMS     *int
	httpsMS       *int
}

func terminateGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

func runSession(ctx context.Context, protocol, remote, profile string, trace func(string)) sessionResult {
	base := sessionResult{status: "unknown", stage: "resource"}
	if ctx.Err() != nil {
		return base
	}
	dir, err := os.MkdirTemp("", "openvpn-check-")
	if err != nil {
		return base
	}
	defer os.RemoveAll(dir)

	transport := "udp4"
	if protocol == "tcp" {
		transport = "tcp4-client"
	}
	config := fmt.Sprintf(`client
dev tun
dev-node unix:/usr/local/bin/vpn-tun-probe
script-security 2
setenv VGATE_RESULT_DIR %s
proto %s
%s
socks-proxy 127.0.0.1 1080
nobind
disable-dco
route-noexec
ifconfig-noexec
pull-filter ignore "setenv"
pull-filter ignore "route-ipv6"
pull-filter ignore "redirect-gateway"
pull-filter ignore "dns"
pull-filter ignore "dhcp-option"
allow-compression no
connect-retry-max 1
resolv-retry 0
tls-exit
verb 3
%s
`, dir, transport, remote, profile)
	configFile := filepath.Join(dir, "client.ovpn")
	if err := os.WriteFile(configFile, []byte(config), 0600); err != nil {
		return base
	}
	cmd := exec.Command("openvpn", "--config", configFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return base
	}
	cmd.Stderr = cmd.Stdout
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return base
	}
	events := make(chan string, 4)
	go func() {
		scan := bufio.NewScanner(output)
		for scan.Scan() {
			line := scan.Text()
			if trace != nil {
				trace(line)
			}
			var event string
			switch {
			case strings.HasSuffix(line, "Initialization Sequence Completed"):
				event = "connected"
			case strings.Contains(line, "SOCKS") && (strings.Contains(line, "failed") || strings.Contains(line, "error")):
				event = "warp"
			case strings.Contains(line, "Options error") || strings.Contains(line, "AF_UNIX") ||
				strings.Contains(line, "TUN/TAP device") || strings.Contains(line, "process for tun:"):
				event = "resource"
			}
			if event != "" {
				select {
				case events <- event:
				default:
				}
			}
		}
		close(events)
	}()
	defer func() {
		terminateGroup(cmd)
		for range events {
		}
		_ = cmd.Wait()
	}()

	result := sessionResult{status: "failed", stage: "openvpn", attempted: true}
	deadline := time.NewTimer(openVPNBudget)
	defer deadline.Stop()

	for {
		select {
		case <-ctx.Done():
			base.attempted = true
			return base
		case <-deadline.C:
			return result
		case event, ok := <-events:
			switch {
			case !ok:
				return result
			case event == "connected":
				duration := time.Since(start)
				if duration > openVPNBudget {
					return result
				}
				ms := int(duration.Milliseconds())
				return waitForTunnel(ctx, dir, &ms)
			case event == "warp", event == "resource":
				return sessionResult{status: "unknown", stage: event}
			}
		}
	}
}

func waitForTunnel(ctx context.Context, dir string, connectMS *int) sessionResult {
	result := sessionResult{status: "unknown", stage: "resource", attempted: true, connectMS: connectMS}
	if err := marker(dir, "connected", nil); err != nil {
		return result
	}
	deadline := time.NewTimer(httpsBudget + 250*time.Millisecond)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		body, err := os.ReadFile(filepath.Join(dir, "result"))
		if err == nil {
			var report tunnelResult
			if json.Unmarshal(body, &report) != nil || report.Millis < 0 || report.Millis > maxHTTPSMillis {
				return result
			}
			result.httpsMS = &report.Millis
			result.status, result.stage = "failed", "https"
			if report.Success {
				result.status, result.stage = "verified", "connected"
			}
			return result
		}
		if !errors.Is(err, os.ErrNotExist) {
			return result
		}
		select {
		case <-ctx.Done():
			return result
		case <-deadline.C:
			return result
		case <-tick.C:
		}
	}
}
