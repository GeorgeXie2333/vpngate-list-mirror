package main

import (
	"strings"
	"testing"
)

const fixture = "client\ndev tun\nproto udp\nremote 8.8.8.8 1194\ncipher AES-128-CBC\nauth SHA1\n" +
	"<ca>\nfixture\n</ca>\n<cert>\nfixture\n</cert>\n<key>\nfixture\n</key>\n"

func TestSanitizeVPNGateProfile(t *testing.T) {
	node := target{IP: "8.8.8.8", Protocol: "udp"}
	endpoints, profile, err := supportedProfile(node, []byte(fixture))
	if err != nil || len(endpoints) != 1 || !strings.Contains(profile, "data-ciphers-fallback AES-128-CBC") {
		t.Fatalf("valid UDP profile rejected: %v", err)
	}
	for _, raw := range []string{
		fixture + "up /bin/sh\n",
		fixture + "socks-proxy localhost 1000\n",
		fixture + "remote 169.254.169.254 1194\n",
		fixture + "remote 8.8.8.8 1194 tcp\n",
		strings.ReplaceAll(fixture, "fixture", "</key>"),
		strings.ReplaceAll(fixture, "1194", "25"),
	} {
		if _, _, err := supportedProfile(node, []byte(raw)); err == nil {
			t.Fatal("unsupported profile accepted")
		}
	}
}
