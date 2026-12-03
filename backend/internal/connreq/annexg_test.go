package connreq

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestAnnexGDatagramFormat(t *testing.T) {
	b := BuildAnnexGDatagram("203.0.113.9:30000", "cr-user", "s3cret", time.Unix(1700000000, 0))
	s := string(b)
	re := regexp.MustCompile(`^GET http://203\.0\.113\.9:30000\?ts=1700000000&id=(\d+)&un=cr-user&cn=([0-9a-f]{16})&sig=([0-9a-f]{40}) HTTP/1\.1\r\nHost: 203\.0\.113\.9:30000\r\n\r\n$`)
	m := re.FindStringSubmatch(s)
	if m == nil {
		t.Fatalf("datagram does not match Annex G.2.2 shape:\n%q", s)
	}
	if want := SignAnnexG("s3cret", "1700000000", m[1], "cr-user", m[2]); m[3] != want {
		t.Errorf("sig = %s, want HMAC-SHA1(password, ts+id+un+cn) = %s", m[3], want)
	}
}

func TestSendUDPDeliversRepeatedDatagrams(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := SendUDP(ctx, pc.LocalAddr().String(), "u", "p", allowAll); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	got := 0
	for got < udpSendCount {
		_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			break
		}
		if !strings.HasPrefix(string(buf[:n]), "GET http://") {
			t.Fatalf("unexpected payload %q", buf[:n])
		}
		got++
	}
	if got != udpSendCount {
		t.Errorf("received %d datagrams, want %d", got, udpSendCount)
	}
}

func TestSendUDPRejectsBadAddress(t *testing.T) {
	if err := SendUDP(context.Background(), "", "u", "p", allowAll); err == nil {
		t.Error("empty address accepted")
	}
	if err := SendUDP(context.Background(), "no-port", "u", "p", allowAll); err == nil {
		t.Error("address without port accepted")
	}
}

func allowAll(net.IP) error { return nil }

func TestParseUDPAddress(t *testing.T) {
	good := map[string]string{
		"203.0.113.9:30000":       "203.0.113.9:30000",
		" 203.0.113.9:30000 ":     "203.0.113.9:30000",
		"[2001:db8::1]:7547":      "[2001:db8::1]:7547",
		"[::ffff:203.0.113.9]:99": "203.0.113.9:99",
	}
	for in, want := range good {
		got, err := ParseUDPAddress(in)
		if err != nil {
			t.Errorf("ParseUDPAddress(%q) error: %v", in, err)
			continue
		}
		if got.String() != want {
			t.Errorf("ParseUDPAddress(%q) = %s, want %s", in, got, want)
		}
	}
	for _, in := range []string{
		"", "no-port", "203.0.113.9", "cpe.example.net:30000", "localhost:30000",
		"203.0.113.9:0", "203.0.113.9:http", "[fe80::1%eth0]:30000", "203.0.113.9:99999",
	} {
		if _, err := ParseUDPAddress(in); err == nil {
			t.Errorf("ParseUDPAddress(%q) accepted, want error", in)
		}
	}
}

// A CPE controls UDPConnectionRequestAddress. Pointed at loopback or the
// cloud metadata address, the ACS must refuse before any datagram (which
// carries the CR username and an HMAC keyed by the CR password) leaves.
func TestSendUDPRefusesTargetsOutsidePolicy(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	policy := func(ip net.IP) error {
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return errors.New("forbidden")
		}
		return nil
	}
	for _, addr := range []string{pc.LocalAddr().String(), "169.254.169.254:80", "[::ffff:127.0.0.1]:" + portOf(t, pc)} {
		err := SendUDP(t.Context(), addr, "u", "p", policy)
		if !errors.Is(err, ErrBlockedByPolicy) {
			t.Errorf("SendUDP(%s) err = %v, want ErrBlockedByPolicy", addr, err)
		}
	}
	_ = pc.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, _, err := pc.ReadFrom(make([]byte, 2048)); err == nil {
		t.Fatalf("a datagram (%d bytes) reached a target the policy refuses", n)
	}
}

func TestSendUDPRefusesHostnamesAndNilPolicy(t *testing.T) {
	if err := SendUDP(t.Context(), "localhost:30000", "u", "p", allowAll); err == nil {
		t.Error("hostname accepted; only literal IP:port may be dialled")
	}
	if err := SendUDP(t.Context(), "203.0.113.9:30000", "u", "p", nil); err == nil {
		t.Error("nil policy accepted; SendUDP must fail closed")
	}
}

func portOf(t *testing.T, pc net.PacketConn) string {
	t.Helper()
	_, port, err := net.SplitHostPort(pc.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}
