package worker

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"
)

// newTestTLSListener starts a TLS listener with a throwaway self-signed cert.
func newTestTLSListener(t *testing.T) net.Listener {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "ashan-frp-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tlsLn := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}}})

	go func() {
		for {
			conn, err := tlsLn.Accept()
			if err != nil {
				return
			}
			// Accept on a tls.Listener does not handshake; complete it so the
			// probe observes a real TLS session before we hang up.
			if tc, ok := conn.(*tls.Conn); ok {
				_ = tc.SetDeadline(time.Now().Add(3 * time.Second))
				_ = tc.Handshake()
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = tlsLn.Close() })
	return tlsLn
}

// freePort returns a port that is closed at the moment of the call.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestTcpPortOpen(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	openPort := ln.Addr().(*net.TCPAddr).Port
	if !tcpPortOpen("127.0.0.1", openPort, time.Second) {
		t.Fatalf("expected port %d to be reachable", openPort)
	}
	if tcpPortOpen("127.0.0.1", freePort(t), 300*time.Millisecond) {
		t.Fatal("expected closed port to be unreachable")
	}
	if tcpPortOpen("", 7000, time.Second) {
		t.Fatal("empty host must never be considered reachable")
	}
}

func TestTlsPortAnswers(t *testing.T) {
	tlsLn := newTestTLSListener(t)
	port := tlsLn.Addr().(*net.TCPAddr).Port

	if !tlsPortAnswers("127.0.0.1", port) {
		t.Fatalf("expected TLS listener on %d to answer", port)
	}
	if tlsPortAnswers("127.0.0.1", freePort(t)) {
		t.Fatal("expected closed port to fail the TLS probe")
	}

	// A plain TCP listener that never speaks TLS must not count as a live
	// HTTPS frontend (this is the failure mode of a hung node).
	plain, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer plain.Close()
	go func() {
		for {
			conn, err := plain.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	if tlsPortAnswers("127.0.0.1", plain.Addr().(*net.TCPAddr).Port) {
		t.Fatal("plain TCP listener must not pass the TLS probe")
	}
}

func TestNodeCarriesTunnelsRejectsEmptyIP(t *testing.T) {
	if nodeCarriesTunnels("") {
		t.Fatal("empty IP must not be considered usable")
	}
}
