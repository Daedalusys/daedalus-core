package fleet

// This file tests internal/fleet's mTLS client (internal test package: it asserts
// the unexported tlsConfigFor and swaps the gRPC dial injection seam for bufconn,
// so it cannot be an external test package).
// Hard line: missing CA / client certificate / private key always rejects;
// InsecureSkipVerify is always false.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/test/bufconn"
)

// TestDial_RejectsMissingCA pins the fail-closed hard line: no CA means no
// connection (never fall back to plaintext or InsecureSkipVerify).
func TestDial_RejectsMissingCA(t *testing.T) {
	cfg := DialConfig{
		Addr:     "10.0.0.5:9443",
		CertPath: "/tmp/does-not-matter.crt",
		KeyPath:  "/tmp/does-not-matter.key",
	}
	client, closer, err := Dial(context.Background(), cfg)
	if err == nil {
		t.Fatal("缺 CAPath 必须拒绝建连")
	}
	if !strings.HasPrefix(err.Error(), "fleet: ") {
		t.Errorf("错误文案前缀 = %q, want %q", err.Error(), "fleet: ")
	}
	if client != nil {
		t.Errorf("失败时 client 必须为 nil, got %v", client)
	}
	if closer != nil {
		t.Error("失败时不得返回关闭函数")
	}
}

// TestDial_RejectsMissingCertOrKey table-covers missing client certificate and
// key combinations: missing CertPath / missing KeyPath / both, all rejected.
func TestDial_RejectsMissingCertOrKey(t *testing.T) {
	cases := []struct {
		name     string
		certPath string
		keyPath  string
	}{
		{"缺 CertPath", "", "/tmp/does-not-matter.key"},
		{"缺 KeyPath", "/tmp/does-not-matter.crt", ""},
		{"两者都缺", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DialConfig{
				Addr:     "10.0.0.5:9443",
				CAPath:   "/tmp/does-not-matter-ca.pem",
				CertPath: tc.certPath,
				KeyPath:  tc.keyPath,
			}
			client, _, err := Dial(context.Background(), cfg)
			if err == nil {
				t.Fatal("缺客户端证书或私钥必须拒绝建连")
			}
			if !strings.HasPrefix(err.Error(), "fleet: ") {
				t.Errorf("错误文案前缀 = %q, want %q", err.Error(), "fleet: ")
			}
			if client != nil {
				t.Errorf("失败时 client 必须为 nil, got %v", client)
			}
		})
	}
}

// TestDial_TLSConfigNeverInsecureSkipVerify pins the TLS config hard-line fields:
// InsecureSkipVerify always false, RootCAs non-nil, exactly one client
// certificate, minimum version TLS 1.2.
func TestDial_TLSConfigNeverInsecureSkipVerify(t *testing.T) {
	pki := newTestPKI(t)
	cfg := DialConfig{
		Addr:     "10.0.0.5:9443",
		CAPath:   pki.caPath,
		CertPath: pki.clientCertPath,
		KeyPath:  pki.clientKeyPath,
	}
	tlsCfg, err := tlsConfigFor(cfg)
	if err != nil {
		t.Fatalf("tlsConfigFor: %v", err)
	}
	if tlsCfg.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify 必须为 false——跳过服务端证书校验是硬线禁止的")
	}
	if tlsCfg.RootCAs == nil {
		t.Error("RootCAs 不得为 nil")
	}
	if len(tlsCfg.Certificates) != 1 {
		t.Errorf("客户端证书数 = %d, want 1", len(tlsCfg.Certificates))
	}
	if tlsCfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = %#x, want %#x(TLS 1.2)", tlsCfg.MinVersion, tls.VersionTLS12)
	}
}

// TestDial_ServerNameFallsBackToAddrHost pins ServerName's default source:
// when not explicit, take the host segment of Addr.
func TestDial_ServerNameFallsBackToAddrHost(t *testing.T) {
	pki := newTestPKI(t)
	cfg := DialConfig{
		Addr:     "10.0.0.5:9443",
		CAPath:   pki.caPath,
		CertPath: pki.clientCertPath,
		KeyPath:  pki.clientKeyPath,
	}
	tlsCfg, err := tlsConfigFor(cfg)
	if err != nil {
		t.Fatalf("tlsConfigFor: %v", err)
	}
	if tlsCfg.ServerName != "10.0.0.5" {
		t.Errorf("ServerName = %q, want %q", tlsCfg.ServerName, "10.0.0.5")
	}
}

// TestDial_SucceedsOverBufconnWithMutualTLS proves end-to-end that mutual TLS
// works: self-signed CA + server/client certs, one Heartbeat round trip over bufconn.
func TestDial_SucceedsOverBufconnWithMutualTLS(t *testing.T) {
	pki := newTestPKI(t)
	lis := bufconn.Listen(1024 * 1024)
	defer lis.Close()
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsServerConfig(pki, certPoolForTest(t, pki.caPath)))))
	agentv1.RegisterAgentServiceServer(srv, heartbeatStub{})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	defer overrideDialForBufconn(t, lis)()

	client, closer, err := Dial(context.Background(), DialConfig{
		Addr:       "passthrough:///bufnet",
		ServerName: pki.serverName,
		CAPath:     pki.caPath,
		CertPath:   pki.clientCertPath,
		KeyPath:    pki.clientKeyPath,
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer closer()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := client.Heartbeat(ctx, &agentv1.HeartbeatRequest{NodeId: "n1", StatusSummary: "ok"})
	if err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if !resp.GetAck() {
		t.Error("Heartbeat 应回 ack=true")
	}
}

// certPoolForTest reads a CA file into a cert pool.
func certPoolForTest(t *testing.T, caPath string) *x509.CertPool {
	t.Helper()
	pemBytes, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatalf("读 CA: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		t.Fatal("CA 文件未含可用证书")
	}
	return pool
}

// tlsServerConfig is the test server TLS config: requires and verifies client certificates.
func tlsServerConfig(pki testPKI, pool *x509.CertPool) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{pki.serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
	}
}

// overrideDialForBufconn points the dial injection seam at an in-memory dialer and returns a restore function.
func overrideDialForBufconn(t *testing.T, lis *bufconn.Listener) func() {
	t.Helper()
	orig := dialContext
	dialContext = func(ctx context.Context, target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
		opts = append(opts, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}))
		return grpc.DialContext(ctx, target, opts...)
	}
	return func() { dialContext = orig }
}

// heartbeatStub is an agent stub implementing only Heartbeat (other RPCs are Unimplemented).
type heartbeatStub struct {
	agentv1.UnimplementedAgentServiceServer
}

func (heartbeatStub) Heartbeat(_ context.Context, _ *agentv1.HeartbeatRequest) (*agentv1.HeartbeatResponse, error) {
	return &agentv1.HeartbeatResponse{Ack: true, NextHeartbeatSeconds: 30}, nil
}

// testPKI is one-shot test certificate material: a self-signed CA plus server/client certs it issued.
type testPKI struct {
	caPath         string
	serverName     string
	serverCert     tls.Certificate
	clientCertPath string
	clientKeyPath  string
}

// newTestPKI generates a self-signed CA and both end certificates in a temp directory.
func newTestPKI(t *testing.T) testPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成 CA 私钥: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "daedalus-fleet-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("签发 CA 证书: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("解析 CA 证书: %v", err)
	}
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatalf("写 CA: %v", err)
	}

	const serverName = "daedalus-agent.test"
	serverCertPath, serverKeyPath := issueTestCert(t, dir, "server", caCert, caKey, serverName, []string{serverName}, x509.ExtKeyUsageServerAuth)
	clientCertPath, clientKeyPath := issueTestCert(t, dir, "client", caCert, caKey, "daedalus-control-plane", nil, x509.ExtKeyUsageClientAuth)

	serverCert, err := tls.LoadX509KeyPair(serverCertPath, serverKeyPath)
	if err != nil {
		t.Fatalf("加载服务端证书: %v", err)
	}
	return testPKI{
		caPath:         caPath,
		serverName:     serverName,
		serverCert:     serverCert,
		clientCertPath: clientCertPath,
		clientKeyPath:  clientKeyPath,
	}
}

// issueTestCert has the CA issue a certificate and returns the cert and key paths.
func issueTestCert(t *testing.T, dir, name string, caCert *x509.Certificate, caKey *ecdsa.PrivateKey, cn string, dnsNames []string, eku x509.ExtKeyUsage) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成 %s 私钥: %v", name, err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{eku},
		DNSNames:     dnsNames,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("签发 %s 证书: %v", name, err)
	}
	certPath = filepath.Join(dir, name+".crt")
	keyPath = filepath.Join(dir, name+".key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("写 %s 证书: %v", name, err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("序列化 %s 私钥: %v", name, err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("写 %s 私钥: %v", name, err)
	}
	return certPath, keyPath
}
