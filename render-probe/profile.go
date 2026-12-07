package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

const maxProfile = 176000

var (
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	nodePattern   = regexp.MustCompile(`^v1:[0-9a-f]{64}$`)
	cipherPattern = regexp.MustCompile(`^[A-Za-z0-9:-]+$`)
	optionPattern = regexp.MustCompile(`^[A-Za-z0-9._ -]+$`)
	errConfig     = errors.New("unsupported profile")
)

type descriptor struct {
	Path string `json:"path"`
	Hash string `json:"sha256"`
	Size int    `json:"bytes"`
}

func (d descriptor) matches(body []byte) bool {
	sum := sha256.Sum256(body)
	return len(body) == d.Size && hex.EncodeToString(sum[:]) == d.Hash
}

type target struct {
	ID       string     `json:"id"`
	IP       string     `json:"ip"`
	Protocol string     `json:"protocol"`
	Hash     string     `json:"config_sha256"`
	Config   descriptor `json:"config"`
}

var blockedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func publicIPv4(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	for _, prefix := range blockedNetworks {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func (t target) valid() bool {
	return nodePattern.MatchString(t.ID) && digestPattern.MatchString(t.Hash) &&
		(t.Protocol == "tcp" || t.Protocol == "udp") &&
		t.Config.Path == "pool/configs/"+t.Hash+".json" &&
		digestPattern.MatchString(t.Config.Hash) && t.Config.Size > 0 && t.Config.Size <= maxProfile
}

func decodeProfile(t target, body []byte) ([]byte, error) {
	var profile struct {
		Version int    `json:"schema_version"`
		Kind    string `json:"kind"`
		Data    string `json:"openvpn_config_base64"`
		Hash    string `json:"openvpn_config_sha256"`
		Size    int    `json:"openvpn_config_bytes"`
	}
	if !t.Config.matches(body) || json.Unmarshal(body, &profile) != nil ||
		profile.Version != 1 || profile.Kind != "vpngate-pool-config" || profile.Hash != t.Hash {
		return nil, errors.New("profile descriptor mismatch")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(profile.Data)
	sum := sha256.Sum256(decoded)
	if err != nil || len(decoded) != profile.Size || len(decoded) > 131072 || hex.EncodeToString(sum[:]) != t.Hash {
		return nil, errors.New("profile contents mismatch")
	}
	return decoded, nil
}

// Only directives reproduced below are ever passed to OpenVPN. Raw profiles
// may contain commands, proxy overrides, or inline files with misleading tags.
func supportedProfile(t target, raw []byte) ([]string, string, error) {
	if !publicIPv4(t.IP) || bytes.ContainsAny(raw, "\x00") {
		return nil, "", errConfig
	}
	var remotes [][]string
	var safe []string
	blocks := map[string]bool{}
	seen := map[string]bool{}
	block, proto := "", ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if block != "" {
			if line == "</"+block+">" {
				block = ""
			} else if strings.HasPrefix(line, "<") {
				return nil, "", errConfig
			}
			safe = append(safe, line)
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "<") {
			block = strings.TrimSuffix(strings.TrimPrefix(line, "<"), ">")
			switch block {
			case "ca", "cert", "key", "tls-auth", "tls-crypt", "tls-crypt-v2":
				if blocks[block] || line != "<"+block+">" {
					return nil, "", errConfig
				}
				blocks[block] = true
				safe = append(safe, line)
				continue
			default:
				return nil, "", errConfig
			}
		}
		if i := strings.IndexAny(line, "#;"); i >= 0 {
			line = line[:i]
		}
		args := strings.Fields(line)
		option := strings.TrimPrefix(args[0], "--")
		if option != "remote" && seen[option] {
			return nil, "", errConfig
		}
		seen[option] = true
		switch option {
		case "remote":
			if len(args) < 3 || len(args) > 4 || args[1] != t.IP {
				return nil, "", errConfig
			}
			remotes = append(remotes, args[2:])
		case "proto":
			if len(args) != 2 {
				return nil, "", errConfig
			}
			proto = args[1]
		case "dev":
			if len(args) != 2 || args[1] != "tun" {
				return nil, "", errConfig
			}
		case "client", "tls-client", "pull", "verb", "nobind", "persist-key", "persist-tun", "resolv-retry":
			// Replaced by the fixed client policy.
		case "cipher", "data-ciphers", "data-ciphers-fallback", "auth":
			if len(args) != 2 || !cipherPattern.MatchString(args[1]) {
				return nil, "", errConfig
			}
			safe = append(safe, option+" "+args[1])
		case "remote-cert-tls", "key-direction", "tls-version-min", "verify-x509-name":
			if len(args) < 2 || len(args) > 3 || !optionPattern.MatchString(strings.Join(args[1:], " ")) {
				return nil, "", errConfig
			}
			safe = append(safe, strings.Join(append([]string{option}, args[1:]...), " "))
		default:
			return nil, "", errConfig
		}
	}
	if block != "" || !blocks["ca"] || !blocks["cert"] || !blocks["key"] || len(remotes) == 0 || len(remotes) > 8 {
		return nil, "", errConfig
	}
	// OpenVPN 2.7 ignores cipher for negotiated sessions. Keep compatibility
	// with servers that rely on the profile's legacy cipher.
	if seen["cipher"] && !seen["data-ciphers-fallback"] {
		for _, line := range safe {
			if cipher, ok := strings.CutPrefix(line, "cipher "); ok {
				safe = append(safe, "data-ciphers-fallback "+cipher)
				if !seen["data-ciphers"] {
					safe = append(safe, "data-ciphers "+cipher)
				}
				break
			}
		}
	}
	var endpoints []string
	for _, remote := range remotes {
		port, err := strconv.Atoi(remote[0])
		if err != nil || port < 1 || port > 65535 || port == 25 || port == 465 || port == 587 {
			return nil, "", errConfig
		}
		transport := proto
		if len(remote) == 2 {
			transport = remote[1]
		}
		switch transport {
		case "tcp", "tcp4", "tcp-client", "tcp4-client":
			transport = "tcp"
		case "udp", "udp4", "":
			transport = "udp"
		}
		if transport != t.Protocol {
			return nil, "", errConfig
		}
		line := fmt.Sprintf("remote %s %d", t.IP, port)
		duplicate := false
		for _, existing := range endpoints {
			duplicate = duplicate || line == existing
		}
		if !duplicate {
			endpoints = append(endpoints, line)
		}
	}
	return endpoints, strings.Join(safe, "\n"), nil
}
