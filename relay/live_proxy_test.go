package main

import (
	"bytes"
	"net"
	"os"
	"testing"
	"time"

	"github.com/pion/stun/v3"
)

// TestLiveUpstreamProxy checks a real SOCKS5 proxy end to end: it allocates
// through the relay, sends a DNS query and a STUN binding request, and checks
// that the outside world sees the proxy's address. Opt-in because it needs a
// proxy with UDP ASSOCIATE and outbound network access:
//
//	DLPCC_LIVE_PROXY=socks5://[user:pass@]host:port go test ./relay -run TestLiveUpstreamProxy -v
func TestLiveUpstreamProxy(t *testing.T) {
	proxyURL := os.Getenv("DLPCC_LIVE_PROXY")
	if proxyURL == "" {
		t.Skip("DLPCC_LIVE_PROXY not set")
	}
	if _, err := parseSocksProxy(proxyURL); err != nil {
		t.Fatal(err)
	}
	cfg := startServer(t, "-upstream-proxy", proxyURL, "-relay-bind", "0.0.0.0")
	if cfg.UpstreamProxy == nil {
		t.Fatal("no proxy in config")
	}

	user, pass := nodeCredential(cfg.Secret, time.Hour)
	relayConn, err := dial(t, cfg, user, pass).Allocate()
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	defer relayConn.Close()

	relayAddr, ok := relayConn.LocalAddr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("relay addr type %T", relayConn.LocalAddr())
	}
	t.Logf("relay address advertised: %v", relayAddr)
	if relayAddr.IP.IsLoopback() || relayAddr.IP.IsPrivate() {
		t.Fatalf("relay address is not public: %v", relayAddr)
	}

	// DNS through the proxy: proves UDP datagrams make it out and replies
	// come back and are matched to the allocation's permission.
	query := []byte{
		0x12, 0x34, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x07, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0x03, 'c', 'o', 'm', 0x00,
		0x00, 0x01, 0x00, 0x01,
	}
	if _, err := relayConn.WriteTo(query, &net.UDPAddr{IP: net.IPv4(1, 1, 1, 1), Port: 53}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1500)
	_ = relayConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, from, err := relayConn.ReadFrom(buf)
	if err != nil || n < 12 || !bytes.Equal(buf[:2], []byte{0x12, 0x34}) {
		t.Fatalf("dns reply: n=%d from=%v err=%v", n, from, err)
	}
	t.Logf("dns reply from %v: %d bytes", from, n)

	// STUN tells us the source address the outside world sees.
	ips, err := net.LookupIP("stun.l.google.com")
	if err != nil {
		t.Skipf("can't resolve stun server: %v", err)
	}
	var stunAddr *net.UDPAddr
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil {
			stunAddr = &net.UDPAddr{IP: ip4, Port: 19302}
			break
		}
	}
	if stunAddr == nil {
		t.Skip("stun.l.google.com has no IPv4 address")
	}
	req := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	if _, err := relayConn.WriteTo(req.Raw, stunAddr); err != nil {
		t.Fatal(err)
	}
	_ = relayConn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, from, err = relayConn.ReadFrom(buf)
	if err != nil {
		t.Fatalf("stun reply: %v", err)
	}
	res := &stun.Message{Raw: append([]byte(nil), buf[:n]...)}
	if err := res.Decode(); err != nil {
		t.Fatalf("decode stun: %v", err)
	}
	var mapped stun.XORMappedAddress
	if err := mapped.GetFrom(res); err != nil {
		t.Fatalf("no xor-mapped-address: %v", err)
	}
	t.Logf("stun reply from %v, outside world sees %v", from, mapped.String())
	if mapped.IP.String() != relayAddr.IP.String() {
		t.Fatalf("exit IP %v differs from advertised relay IP %v", mapped.IP, relayAddr.IP)
	}
}
