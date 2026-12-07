package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os/exec"
	"testing"
	"time"
)

func TestGuardPerProtocol(t *testing.T) {
	before := map[string]bool{"tcp": true, "udp": true}
	after := map[string]bool{"tcp": true}
	rows := []result{{ID: "accepted", Protocol: "tcp", Status: "failed"}, {Protocol: "udp", Status: "failed"}}
	approved := guardFailures(rows, before, after)
	if len(approved) != 1 || approved[0].ID != "accepted" {
		t.Fatal("failed control affected the wrong protocol")
	}
	for range 9 {
		rows = append(rows, result{Protocol: "tcp", Status: "failed"})
	}
	if len(guardFailures(rows, before, before)) != 1 {
		t.Fatal("high TCP failure rate did not suppress TCP failures independently")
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
	for protocol, command := range map[string]byte{"tcp": 1, "udp": 3} {
		t.Run(protocol, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			socksCommand := make(chan byte, 1)
			listener.SetDeadline(time.Now().Add(3 * time.Second))
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					socksCommand <- 0
					return
				}
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(2 * time.Second))
				var greeting [2]byte
				if _, err := io.ReadFull(conn, greeting[:]); err != nil || greeting[0] != 5 {
					socksCommand <- 0
					return
				}
				if _, err := io.CopyN(io.Discard, conn, int64(greeting[1])); err != nil {
					socksCommand <- 0
					return
				}
				if _, err := conn.Write([]byte{5, 0}); err != nil {
					socksCommand <- 0
					return
				}
				var header [4]byte
				if _, err := io.ReadFull(conn, header[:]); err != nil || header[0] != 5 {
					socksCommand <- 0
					return
				}
				socksCommand <- header[1]
			}()
			outcome := runSession(ctx, protocol, "remote 8.8.8.8 1194", profile, func(line string) { t.Log(line) })
			if got := <-socksCommand; got != command || outcome.status == "verified" {
				t.Fatalf("SOCKS command = %d, want %d; probe result: %s/%s", got, command, outcome.status, outcome.stage)
			}
		})
	}
}
