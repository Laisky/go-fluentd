//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package controller_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"gofluentd/internal/controller"
)

func privateInterface(t *testing.T) (string, string) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	_, carrier, _ := net.ParseCIDR("100.64.0.0/10")
	for _, device := range interfaces {
		if device.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := device.Addrs()
		if err != nil {
			continue
		}
		var private []string
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err == nil && ip.To4() != nil && (ip.IsPrivate() || carrier.Contains(ip)) {
				private = append(private, ip.String())
			}
		}
		if len(private) == 1 {
			return device.Name, private[0]
		}
	}
	t.Skip("no private IPv4 interface available")
	return "", ""
}

func privatePort(t *testing.T, ip string) string {
	t.Helper()
	ln, err := net.Listen("tcp4", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err = ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func privateConfig(t *testing.T, endpoint, address string) controller.OTLPServiceConfig {
	t.Helper()
	c, err := controller.ParseOTLPServiceConfig(map[string]interface{}{
		"enabled":                  true,
		"private_http_listen_addr": address,
	})
	if err != nil {
		t.Fatalf("private HTTP config: %v", err)
	}
	base := serviceConfig(t, endpoint)
	c.ListenAddress = base.ListenAddress
	c.StorageDirectory = base.StorageDirectory
	c.StorageScanTimeout = base.StorageScanTimeout
	c.BearerTokenEnv = base.BearerTokenEnv
	c.ReplayInterval = base.ReplayInterval
	c.Destinations = base.Destinations
	return *c
}

func TestOTLPServicePrivateHTTPMixedTransportsPersistOneJournal(t *testing.T) {
	iface, ip := privateInterface(t)
	port := privatePort(t, ip)
	var allow atomic.Bool
	type payload struct {
		path string
		body []byte
	}
	received := make(chan payload, 8)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if !allow.Load() {
			w.WriteHeader(503)
			return
		}
		received <- payload{r.URL.Path, b}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	}))
	defer peer.Close()
	c := privateConfig(t, peer.URL, net.JoinHostPort(iface, port))
	cert, key, _, pool, _ := serviceCertificates(t)
	c.TLSCertFile, c.TLSKeyFile = cert, key
	s := serviceStart(t, c)
	plain := &http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second}
	secure := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}, Timeout: 3 * time.Second}
	defer plain.CloseIdleConnections()
	defer secure.CloseIdleConnections()
	httpURL := "http://" + net.JoinHostPort(ip, port)
	httpsURL := "https://" + s.Addr().String()
	for _, signal := range []string{"logs", "metrics", "traces"} {
		body := serviceFixture(t, signal, "application/json")
		if code, _ := servicePost(t, plain, httpURL+"/v1/"+signal, "", "", "", body); code != 401 {
			t.Fatalf("%s anonymous: %d", signal, code)
		}
		if code, _ := servicePost(t, plain, httpURL+"/v1/"+signal, "", "", "private-test-ingress", body); code != 415 {
			t.Fatalf("%s missing content type: %d", signal, code)
		}
		if code, _ := servicePost(t, secure, httpsURL+"/v1/"+signal, "application/json", "", "wrong", body); code != 401 {
			t.Fatalf("%s TLS auth: %d", signal, code)
		}
	}
	expected := map[string][]byte{}
	for i, signal := range []string{"logs", "metrics", "traces"} {
		body := serviceFixture(t, signal, "application/json")
		expected["/v1/"+signal] = body
		cl, base := plain, httpURL
		if i == 1 {
			cl, base = secure, httpsURL
		}
		code, result := servicePost(t, cl, base+"/v1/"+signal, "application/json", "", "private-test-ingress", body)
		if code != 200 || string(result) != "{}" {
			t.Fatalf("%s: %d %s", signal, code, result)
		}
	}
	plain.CloseIdleConnections()
	secure.CloseIdleConnections()
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	allow.Store(true)
	reopened := serviceStart(t, c)
	for range len(expected) {
		select {
		case p := <-received:
			if !bytes.Equal(expected[p.path], p.body) {
				t.Fatalf("unexpected/duplicate payload %s", p.path)
			}
			delete(expected, p.path)
		case <-time.After(5 * time.Second):
			t.Fatal("queued signal not recovered after restart")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for reopened.Counters().Accepted != 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := reopened.Counters().Accepted; got != 3 {
		t.Fatalf("shared journal receipts = %d, want 3", got)
	}
	if err := reopened.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-received:
		t.Fatalf("unexpected duplicate %s", p.path)
	default:
	}
}

func TestOTLPServicePrivateHTTPRejectsUnsafeConfiguration(t *testing.T) {
	_, ip := privateInterface(t)
	for _, address := range []string{"0.0.0.0:4319", "[::]:4319", "8.8.8.8:4319", "localhost:4319", "127.0.0.1:4319", "not-a-real-interface:4319", "eth0:99999"} {
		t.Run(address, func(t *testing.T) {
			c := privateConfig(t, "http://127.0.0.1:1", address)
			if s, err := controller.StartOTLPService(context.Background(), c); err == nil {
				s.Stop()
				t.Fatal("unsafe address accepted")
			}
			if items, err := os.ReadDir(c.StorageDirectory); err != nil || len(items) != 0 {
				t.Fatalf("invalid config initialized WAL: %v %v", items, err)
			}
		})
	}
	t.Run("mTLS cannot be bypassed", func(t *testing.T) {
		c := privateConfig(t, "http://127.0.0.1:1", net.JoinHostPort(ip, privatePort(t, ip)))
		c.TLSCertFile, c.TLSKeyFile, c.ClientCAFile, _, _ = serviceCertificates(t)
		if s, err := controller.StartOTLPService(context.Background(), c); err == nil {
			s.Stop()
			t.Fatal("private HTTP bypasses mTLS")
		}
	})
	t.Run("second bind conflict releases first", func(t *testing.T) {
		ln, err := net.Listen("tcp4", net.JoinHostPort(ip, "0"))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		c := privateConfig(t, "http://127.0.0.1:1", ln.Addr().String())
		c.ListenAddress = net.JoinHostPort("127.0.0.1", privatePort(t, "127.0.0.1"))
		if s, err := controller.StartOTLPService(context.Background(), c); err == nil {
			s.Stop()
			t.Fatal("private bind conflict accepted")
		}
		if items, err := os.ReadDir(c.StorageDirectory); err != nil || len(items) != 0 {
			t.Fatalf("bind failure initialized WAL: %v %v", items, err)
		}
		reuse, err := net.Listen("tcp", c.ListenAddress)
		if err != nil {
			t.Fatal(fmt.Errorf("primary leaked after private bind failure: %w", err))
		}
		reuse.Close()
	})
}

func TestOTLPServicePrivateHTTPSharedConnectionLimit(t *testing.T) {
	_, ip := privateInterface(t)
	port := privatePort(t, ip)
	c := privateConfig(t, "http://127.0.0.1:1", net.JoinHostPort(ip, port))
	c.MaxConnections = 1
	cert, key, _, pool, _ := serviceCertificates(t)
	c.TLSCertFile, c.TLSKeyFile = cert, key
	s := serviceStart(t, c)
	tlsConfig := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	primary := s.Addr().String()
	private := net.JoinHostPort(ip, port)
	hold := func(conn net.Conn) {
		t.Helper()
		_, err := fmt.Fprint(conn, "POST /v1/logs HTTP/1.1\r\nHost: local\r\nAuthorization: Bearer private-test-ingress\r\nContent-Type: application/json\r\nContent-Length: 100\r\nExpect: 100-continue\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil || res.StatusCode != 100 {
			t.Fatalf("connection not admitted: %v %v", res, err)
		}
	}
	heldTLS, err := tls.Dial("tcp", primary, tlsConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer heldTLS.Close()
	hold(heldTLS)
	plain := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 100 * time.Millisecond}
	if resp, err := plain.Post("http://"+private+"/v1/logs", "application/json", bytes.NewReader([]byte("{}"))); err == nil {
		resp.Body.Close()
		t.Fatal("private HTTP exceeded shared connection limit")
	}
	heldTLS.Close()
	// The opposite listener must get the released slot even while TLS is idle.
	heldPlain, err := net.Dial("tcp", private)
	if err != nil {
		t.Fatal(err)
	}
	defer heldPlain.Close()
	hold(heldPlain)
	secure := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig, DisableKeepAlives: true}, Timeout: 100 * time.Millisecond}
	if resp, err := secure.Post("https://"+primary+"/v1/logs", "application/json", bytes.NewReader([]byte("{}"))); err == nil {
		resp.Body.Close()
		t.Fatal("TLS exceeded shared connection limit")
	}
	heldPlain.Close()
	secure.Timeout = 3 * time.Second
	if code, _ := servicePost(t, secure, "https://"+primary+"/v1/logs", "application/json", "", "private-test-ingress", []byte("{}")); code != 200 {
		t.Fatalf("shared slot not released: %d", code)
	}
	secure.CloseIdleConnections()
	plain.CloseIdleConnections()
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{primary, private} {
		ln, err := net.Listen("tcp", address)
		if err != nil {
			t.Fatal(fmt.Errorf("listener remained bound after stop: %w", err))
		}
		ln.Close()
	}
}

func TestOTLPServicePrivateHTTPKeepsDefaultTLSAndTokenPolicy(t *testing.T) {
	_, ip := privateInterface(t)
	port := privatePort(t, ip)
	c := privateConfig(t, "http://127.0.0.1:1", net.JoinHostPort(ip, port))
	s := serviceStart(t, c)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 3 * time.Second}
	for _, addr := range []string{s.Addr().String(), net.JoinHostPort(ip, port)} {
		url := "http://" + addr + "/v1/logs"
		if code, _ := servicePost(t, client, url, "application/json", "", "wrong", []byte("{}")); code != 401 {
			t.Fatalf("wrong token: %d", code)
		}
		if code, _ := servicePost(t, client, url, "application/json", "", "private-test-ingress", []byte("{}")); code != 200 {
			t.Fatalf("authorized HTTP: %d", code)
		}
	}
	client.CloseIdleConnections()
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	// Opt-in HTTP does not weaken the old non-loopback TLS requirement.
	c.ListenAddress = net.JoinHostPort(ip, privatePort(t, ip))
	if s, err := controller.StartOTLPService(context.Background(), c); err == nil {
		s.Stop()
		t.Fatal("primary nonloopback HTTP accepted")
	}
	c.ListenAddress = "127.0.0.1:0"
	c.BearerTokenEnv = ""
	if s, err := controller.StartOTLPService(context.Background(), c); err == nil {
		s.Stop()
		t.Fatal("anonymous private endpoint accepted")
	}
}
