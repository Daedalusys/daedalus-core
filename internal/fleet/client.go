// client.go is the control-plane-to-agent mTLS gRPC client.
//
// Hard line: a missing CA, client certificate, or private key rejects the
// connection — InsecureSkipVerify is never allowed, and neither is a plaintext
// downgrade without a CA; when ServerName is not explicit, the host segment of
// Addr is used. See the fleet control-plane design §4.4 for the transport
// contract.
package fleet

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"time"

	agentv1 "github.com/Daedalusys/daedalus-sdk/proto/agent/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// dialContext is the gRPC dial injection seam: production uses
// grpc.DialContext and tests swap in a bufconn in-memory dialer to avoid
// binding real ports.
var dialContext = grpc.DialContext

// DialConfig holds all inputs to Dial. Addr is the agent's host:port form
// (tests may use a custom target such as passthrough:///bufnet).
type DialConfig struct {
	Addr        string
	CertPath    string
	KeyPath     string
	CAPath      string
	ServerName  string
	CallTimeout time.Duration
}

// Dial opens an mTLS connection to the agent and returns the client and a
// close function. Any missing credential is rejected before dialing, so no
// half-built connection is ever returned.
func Dial(ctx context.Context, cfg DialConfig) (agentv1.AgentServiceClient, func() error, error) {
	tlsCfg, err := tlsConfigFor(cfg)
	if err != nil {
		return nil, nil, err
	}
	conn, err := dialContext(ctx, cfg.Addr, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	if err != nil {
		return nil, nil, fmt.Errorf("fleet: 连接 %s 失败: %w", cfg.Addr, err)
	}
	return agentv1.NewAgentServiceClient(conn), conn.Close, nil
}

// tlsConfigFor assembles a strict mutual-TLS config: first check the three
// paths are non-empty (any empty one rejects before file I/O), then load the
// certificate and CA, and finally fill the ServerName default.
func tlsConfigFor(cfg DialConfig) (*tls.Config, error) {
	if cfg.CAPath == "" {
		return nil, fmt.Errorf("fleet: CAPath 为空:拒绝无 CA 连接(fail-closed)")
	}
	if cfg.CertPath == "" {
		return nil, fmt.Errorf("fleet: CertPath 为空:客户端证书必填(fail-closed)")
	}
	if cfg.KeyPath == "" {
		return nil, fmt.Errorf("fleet: KeyPath 为空:客户端私钥必填(fail-closed)")
	}

	cert, err := tls.LoadX509KeyPair(cfg.CertPath, cfg.KeyPath)
	if err != nil {
		return nil, fmt.Errorf("fleet: 加载客户端证书失败: %w", err)
	}
	caPEM, err := os.ReadFile(cfg.CAPath)
	if err != nil {
		return nil, fmt.Errorf("fleet: 读取 CA %s 失败: %w", cfg.CAPath, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("fleet: CA %s 未含可用证书", cfg.CAPath)
	}

	serverName := cfg.ServerName
	if serverName == "" {
		host, _, err := net.SplitHostPort(cfg.Addr)
		if err != nil {
			return nil, fmt.Errorf("fleet: Addr %q 无法解析出 host: %w", cfg.Addr, err)
		}
		serverName = host
	}

	return &tls.Config{
		RootCAs:      pool,
		Certificates: []tls.Certificate{cert},
		ServerName:   serverName,
		MinVersion:   tls.VersionTLS12,
		// InsecureSkipVerify stays at its zero value false: skipping server certificate verification is forbidden.
	}, nil
}
