package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWarpPathRequiresOneStrictCheckWithinSharedDeadline(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		good          bool
		calls         int
	}{
		{"ok", "transport", true, 1},
		{"http_403", "ok", true, 2},
		{"timeout", "ok", true, 2},
		{"invalid_204", "http_302", false, 2},
		{"socks_timeout", "transport", false, 2},
	} {
		calls := 0
		ok := checkWarpPath(t.Context(), 1, func(ctx context.Context, url string) string {
			calls++
			deadline, bounded := ctx.Deadline()
			if !bounded || time.Until(deadline) > warpHealthBudget {
				t.Fatal("unbounded check")
			}
			if calls == 1 {
				if url != checkURL || time.Until(deadline) > warpHealthBudget/2 {
					t.Fatal("unexpected primary")
				}
				return tc.first
			}
			if url != backupWarpCheckURL || url == checkURL {
				t.Fatal("unexpected backup")
			}
			return tc.second
		})
		if ok != tc.good || calls != tc.calls {
			t.Fatalf("got %v/%d for %+v", ok, calls, tc)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if checkWarpPath(ctx, 1, func(context.Context, string) string { t.Fatal("checked after cancellation"); return "ok" }) {
		t.Fatal("cancelled check passed")
	}
}

func TestCheckFailuresIgnoresBatchFailureRate(t *testing.T) {
	for _, protocol := range []string{"tcp", "udp"} {
		for _, failed := range []int{8, 10} {
			rows := make([]result, 10)
			for i := range rows {
				rows[i] = result{Protocol: protocol, Attempted: true, Status: "verified", Stage: "connected"}
				if i < failed {
					rows[i].Status, rows[i].Stage = "failed", "openvpn"
				}
			}
			if got := checkFailures(rows, true); got != failed {
				t.Fatalf("%s: got %d failures, want %d", protocol, got, failed)
			}
			if got := checkFailures(rows, false); got != 0 {
				t.Fatal("unhealthy WARP must not count as a node failure")
			}
			for i, row := range rows {
				if i < failed && (row.Status != "unknown" || row.Stage != "warp") {
					t.Fatal("negative result survived failed WARP check")
				}
				if i >= failed && row.Status != "verified" {
					t.Fatal("verified result lost during WARP outage")
				}
			}
		}
	}
}

func TestTunnelDeadlineAndReportBounds(t *testing.T) {
	if openVPNBudget != 15*time.Second || warpHealthBudget != 5*time.Second || httpsBudget != 10*time.Second {
		t.Fatal("unexpected probe budgets")
	}
	for _, tc := range []struct {
		ok      bool
		elapsed time.Duration
		want    tunnelResult
	}{
		{true, 5001 * time.Millisecond, tunnelResult{true, 5001}},
		{true, 10 * time.Second, tunnelResult{true, 10000}},
		{true, 10*time.Second + time.Nanosecond, tunnelResult{false, 10000}},
		{false, 7 * time.Second, tunnelResult{false, 7000}},
	} {
		if got := checkedTunnelResult(tc.ok, tc.elapsed); got != tc.want {
			t.Fatalf("elapsed=%s ok=%v: got %+v, want %+v", tc.elapsed, tc.ok, got, tc.want)
		}
	}
	for _, ms := range []int{5000, 5001, 10000, 10001} {
		dir := t.TempDir()
		body := fmt.Appendf(nil, `{"success":true,"https_ms":%d}`, ms)
		if err := marker(dir, "result", body); err != nil {
			t.Fatal(err)
		}
		connect := 12000
		got := waitForTunnel(context.Background(), dir, &connect)
		if ms <= 10000 {
			if got.status != "verified" || got.httpsMS == nil || *got.httpsMS != ms {
				t.Fatalf("valid result lost at %d ms: %+v", ms, got)
			}
		} else if got.status != "unknown" || got.stage != "resource" {
			t.Fatalf("accepted an out-of-range tunnel result: %+v", got)
		}
	}
}

func TestExhaustedEgressBudgetDefersUnstartedNodes(t *testing.T) {
	s := service{concurrency: 8}
	nodes := []target{{ID: "defer-this-node"}, {ID: "defer-this-too"}}
	rows := s.runSet(context.Background(), "", nodes, func() bool { return false })
	if len(rows) != 0 {
		t.Fatal("unstarted nodes produced probe results")
	}
}

func TestUnauthenticatedTriggerDoesNotReadBody(t *testing.T) {
	s := service{triggerToken: strings.Repeat("a", 32)}
	body := strings.NewReader("the service must leave these bytes unread")
	length := body.Len()
	request := httptest.NewRequest(http.MethodPost, "/v1/run", body)
	response := httptest.NewRecorder()
	s.start(response, request)
	if response.Code != http.StatusUnauthorized || response.Body.Len() != 0 || body.Len() != length {
		t.Fatal("unauthenticated request consumed a body or returned extra data")
	}
}

func TestOpenVPNUsesSOCKSForBothTransports(t *testing.T) {
	if _, err := exec.LookPath("openvpn"); err != nil {
		t.Skip("OpenVPN binary is exercised in the container build")
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1080})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Controlled Test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	rawKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	clientKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey}))
	profile := "<ca>\n" + ca + "</ca>\n<cert>\n" + ca + "</cert>\n<key>\n" + clientKey + "</key>\n"
	t.Run("tcp", func(t *testing.T) {
		checkOpenVPNSOCKS(t, listener, "tcp", profile, 1, func() error {
			conn, err := listener.Accept()
			if err != nil {
				return err
			}
			defer conn.Close()
			header, err := readSOCKSHeader(conn)
			if err != nil {
				return err
			}
			if header[1] != 1 {
				return fmt.Errorf("SOCKS command = %d, want CONNECT", header[1])
			}
			return nil
		})
	})
	t.Run("udp_parallel", func(t *testing.T) {
		const sessions = 8
		checkOpenVPNSOCKS(t, listener, "udp", profile, sessions, func() error {
			return checkUDPAssociations(listener, sessions)
		})
	})
}

func checkOpenVPNSOCKS(t *testing.T, listener *net.TCPListener, protocol, profile string, count int, check func() error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	listener.SetDeadline(deadline)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var sessions sync.WaitGroup
	for range count {
		sessions.Go(func() {
			outcome := runSession(ctx, protocol, "remote 8.8.8.8 1194", profile, func(line string) { t.Log(line) })
			if outcome.status == "verified" {
				t.Error("mock SOCKS relay cannot verify a VPN tunnel")
			}
		})
	}
	err := check()
	cancel()
	sessions.Wait()
	if err != nil {
		t.Fatal(err)
	}
}

func readSOCKSHeader(conn net.Conn) ([4]byte, error) {
	var header [4]byte
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	var greeting [3]byte
	if _, err := io.ReadFull(conn, greeting[:]); err != nil {
		return header, err
	}
	if greeting != [3]byte{5, 1, 0} {
		return header, fmt.Errorf("unexpected SOCKS greeting: %x", greeting)
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return header, err
	}
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return header, err
	}
	if header[0] != 5 || header[2] != 0 {
		return header, fmt.Errorf("unexpected SOCKS request: %x", header)
	}
	return header, nil
}

func checkUDPAssociations(listener *net.TCPListener, sessions int) error {
	relay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return err
	}
	defer relay.Close()
	reply := [10]byte{5, 0, 0, 1, 127, 0, 0, 1}
	binary.BigEndian.PutUint16(reply[8:], uint16(relay.LocalAddr().(*net.UDPAddr).Port))
	ports := make(map[int]bool, sessions)
	for range sessions {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		defer conn.Close()
		header, err := readSOCKSHeader(conn)
		if err != nil {
			return err
		}
		if header[1] != 3 || header[3] != 1 {
			return fmt.Errorf("expected IPv4 UDP ASSOCIATE, got %x", header)
		}
		var source [6]byte
		if _, err := io.ReadFull(conn, source[:]); err != nil {
			return err
		}
		port := int(binary.BigEndian.Uint16(source[4:]))
		if [4]byte(source[:4]) != [4]byte{127, 0, 0, 1} || port == 0 {
			return fmt.Errorf("UDP ASSOCIATE must announce the bound loopback port, got %x", source)
		}
		if ports[port] {
			return fmt.Errorf("two UDP sessions advertised the same port %d", port)
		}
		ports[port] = true
		if _, err := conn.Write(reply[:]); err != nil {
			return err
		}
	}

	relay.SetReadDeadline(time.Now().Add(5 * time.Second))
	var packet [2048]byte
	received := make(map[int]bool, sessions)
	for len(received) < sessions {
		n, source, err := relay.ReadFromUDP(packet[:])
		if err != nil {
			return err
		}
		want := [10]byte{0, 0, 0, 1, 8, 8, 8, 8, 0x04, 0xaa}
		if n <= 10 || [10]byte(packet[:10]) != want || !source.IP.IsLoopback() || !ports[source.Port] {
			return fmt.Errorf("unexpected SOCKS datagram from %s (%d bytes)", source, n)
		}
		received[source.Port] = true
	}
	return nil
}
