package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/n0madic/go-tun2net"
)

const checkURL = "https://cp.cloudflare.com/generate_204"
const httpsBudget = 10 * time.Second
const maxHTTPSMillis = int(httpsBudget / time.Millisecond)

func httpsCheck(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error)) bool {
	transport := &http.Transport{DialContext: dial, DisableKeepAlives: true, DisableCompression: true}
	defer transport.CloseIdleConnections()
	return require204(ctx, checkURL, transport)
}

func require204(ctx context.Context, address string, transport http.RoundTripper) bool {
	return check204(ctx, address, transport) == "ok"
}

// Return only a fixed error category or numeric HTTP status, never any
// response data, URLs or TLS details.
func check204(ctx context.Context, address string, transport http.RoundTripper) string {
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "request"
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "timeout"
		}
		return "transport"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return "http_" + strconv.Itoa(resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1))
	if err == nil && len(body) == 0 && resp.TLS != nil &&
		len(resp.TLS.VerifiedChains) > 0 && len(resp.Header.Values("Transfer-Encoding")) == 0 &&
		(resp.Header.Get("Content-Length") == "" || resp.Header.Get("Content-Length") == "0") {
		return "ok"
	}
	return "invalid_204"
}

type packetTunnel struct {
	conn net.Conn
	info tun2net.TunConfig
}

func (t packetTunnel) TunnelConn() net.Conn      { return t.conn }
func (t packetTunnel) Config() tun2net.TunConfig { return t.info }
func (t packetTunnel) OnReconfigure(func(tun2net.TunConfig)) func() {
	return func() {}
}
func (t packetTunnel) SetInbound(handle func([]byte)) func() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		packet := make([]byte, 65536)
		for {
			n, err := t.conn.Read(packet)
			if err != nil {
				return
			}
			handle(packet[:n])
		}
	}()
	return func() {
		_ = t.conn.Close()
		<-done
	}
}

type tunnelResult struct {
	Success bool `json:"success"`
	Millis  int  `json:"https_ms"`
}

func checkedTunnelResult(ok bool, elapsed time.Duration) tunnelResult {
	return tunnelResult{
		Success: ok && elapsed <= httpsBudget,
		Millis:  min(maxHTTPSMillis, int(elapsed.Milliseconds())),
	}
}

func marker(dir, name string, data []byte) error {
	temp := filepath.Join(dir, name+".tmp")
	if err := os.WriteFile(temp, data, 0600); err != nil {
		return err
	}
	return os.Rename(temp, filepath.Join(dir, name))
}

func runTunnel() error {
	dir := os.Getenv("VGATE_RESULT_DIR")
	fd, err := strconv.Atoi(os.Getenv("TUNTAP_SOCKET_FD"))
	if !filepath.IsAbs(dir) || err != nil || fd < 3 || os.Getenv("TUNTAP_DEV_TYPE") != "tun" {
		return errors.New("missing OpenVPN tunnel descriptor")
	}
	file := os.NewFile(uintptr(fd), "openvpn")
	conn, err := net.FileConn(file)
	_ = file.Close()
	if err != nil {
		return err
	}
	defer conn.Close()
	ip, err := netip.ParseAddr(os.Getenv("ifconfig_local"))
	if err != nil || !ip.Is4() {
		return errors.New("unsupported tunnel address")
	}
	mtu, _ := strconv.ParseUint(os.Getenv("TUNTAP_MTU"), 10, 32)
	stack, err := tun2net.New(packetTunnel{conn: conn, info: tun2net.TunConfig{
		LocalIP: ip, Netmask: netip.MustParseAddr("255.255.255.255"), MTU: uint32(mtu),
		Routes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
	}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	defer stack.Close()
	// The parent signals that OpenVPN reached CONNECTED after opening the socket.
	for {
		if _, err := os.Stat(filepath.Join(dir, "connected")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), httpsBudget)
	defer cancel()
	resolver := &net.Resolver{PreferGo: true, StrictErrors: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return stack.DialContext(ctx, network, "1.1.1.1:53")
	}}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		addrs, err := resolver.LookupNetIP(ctx, "ip4", host)
		if err != nil {
			return nil, err
		}
		for _, addr := range addrs {
			if publicIPv4(addr.String()) {
				conn, err := stack.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
				if err == nil {
					return conn, nil
				}
			}
		}
		return nil, errors.New("no tunnel connection to HTTPS target")
	}
	ok := httpsCheck(ctx, dial)
	elapsed := time.Since(start)
	body, _ := json.Marshal(checkedTunnelResult(ok, elapsed))
	return marker(dir, "result", body)
}
