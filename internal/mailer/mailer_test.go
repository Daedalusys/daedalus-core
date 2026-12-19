package mailer_test

// This file pins delivery behaviour with an in-process SMTP catcher: subject and
// body arrive as expected, every recipient reaches RCPT TO, and a failed dial
// returns an error instead of being swallowed. The catcher implements only the
// minimal session (EHLO/MAIL/RCPT/DATA/QUIT) and never touches real SMTP or
// leaves the host.

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"mime"
	"net"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Daedalusys/daedalus-core/internal/mailer"
	"github.com/Daedalusys/daedalus-core/internal/patrol"
)

// mailer.Sender must work as a patrol.Sender: this is the delivery surface the
// wiring layer receives.
var _ patrol.Sender = (*mailer.Sender)(nil)

// capturedMail is one message received by the catcher. data is the raw DATA
// segment (dot-escaping already undone).
type capturedMail struct {
	from  string
	rcpts []string
	data  string
}

// header extracts the raw (undecoded) value of a header field.
func (m capturedMail) header(t *testing.T, key string) string {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(m.data))
	if err != nil {
		t.Fatalf("解析收到的邮件失败: %v\n原文:\n%s", err, m.data)
	}
	return msg.Header.Get(key)
}

// body returns the body; SMTP uses CRLF on the wire, normalized to LF before
// comparing content.
func (m capturedMail) body(t *testing.T) string {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(m.data))
	if err != nil {
		t.Fatalf("解析收到的邮件失败: %v\n原文:\n%s", err, m.data)
	}
	raw, err := io.ReadAll(msg.Body)
	if err != nil {
		t.Fatalf("读正文失败: %v", err)
	}
	return strings.ReplaceAll(string(raw), "\r\n", "\n")
}

// smtpCatcher is the in-process minimal SMTP server.
type smtpCatcher struct {
	ln    net.Listener
	mails chan capturedMail
	mu    sync.Mutex
	seen  []string         // verbs observed, useful to assert "never reached DATA"
	cert  *tls.Certificate // non-nil advertises and supports STARTTLS/AUTH
	// Non-empty quitReply answers QUIT (default 221): verifies that a failed
	// quit after delivery completed does not turn delivery into an error.
	quitReply string
}

func startSMTPCatcher(t *testing.T) *smtpCatcher {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("起 SMTP 抓取器失败: %v", err)
	}
	c := &smtpCatcher{ln: ln, mails: make(chan capturedMail, 4)}
	t.Cleanup(func() { ln.Close() })
	go c.serve()
	return c
}

// The self-signed certificate is process-wide: x509's system root pool is frozen
// after first load, so creating a new certificate per test makes a second run
// under `go test -count>1` validate the new cert against the old pool and fail
// spuriously.
var (
	tlsCertOnce sync.Once
	tlsCert     tls.Certificate
	tlsCAPath   string
	tlsCertDir  string
)

// TestMain cleans up the process-wide certificate directory.
func TestMain(m *testing.M) {
	code := m.Run()
	if tlsCertDir != "" {
		_ = os.RemoveAll(tlsCertDir)
	}
	os.Exit(code)
}

// tlsTestCert returns the self-signed certificate and CA file path shared by the
// whole test process.
func tlsTestCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	tlsCertOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mailer-tls-")
		if err != nil {
			t.Fatalf("创建测试证书目录失败: %v", err)
		}
		tlsCertDir = dir
		tlsCert, tlsCAPath = selfSignedCertIn(t, dir)
	})
	if tlsCAPath == "" {
		t.Fatal("测试证书未生成")
	}
	return tlsCert, tlsCAPath
}

// startTLSMTPCatcher starts a catcher that advertises STARTTLS and AUTH. The
// self-signed cert is handed to the process default root pool via SSL_CERT_FILE:
// no delivery code changes and no test-only trust switch in production code.
func startTLSMTPCatcher(t *testing.T) *smtpCatcher {
	t.Helper()
	cert, caPath := tlsTestCert(t)
	t.Setenv("SSL_CERT_FILE", caPath)

	c := startSMTPCatcher(t)
	c.cert = &cert
	return c
}

func (c *smtpCatcher) host() string { return "127.0.0.1" }

func (c *smtpCatcher) port() int { return c.ln.Addr().(*net.TCPAddr).Port }

// received fetches one received message without blocking.
func (c *smtpCatcher) received() (capturedMail, bool) {
	select {
	case m := <-c.mails:
		return m, true
	default:
		return capturedMail{}, false
	}
}

// commands returns the uppercased command verbs seen by the catcher.
func (c *smtpCatcher) commands() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.seen...)
}

func (c *smtpCatcher) serve() {
	for {
		conn, err := c.ln.Accept()
		if err != nil {
			return
		}
		go c.handle(conn)
	}
}

func (c *smtpCatcher) handle(rawConn net.Conn) {
	defer rawConn.Close()
	_ = rawConn.SetDeadline(time.Now().Add(10 * time.Second))

	conn := rawConn
	tp := textproto.NewReader(bufio.NewReader(conn))
	reply := func(s string) { fmt.Fprintf(conn, "%s\r\n", s) }

	reply("220 127.0.0.1 ESMTP 抓取器")
	var cur capturedMail
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(verb)
		c.mu.Lock()
		c.seen = append(c.seen, verb)
		c.mu.Unlock()

		switch verb {
		case "EHLO":
			// By default do not advertise STARTTLS/AUTH: configs requiring them
			// must fail on their own rather than be accommodated by the server.
			reply("250-127.0.0.1")
			if c.cert != nil {
				reply("250-STARTTLS")
				reply("250-AUTH PLAIN")
			}
			reply("250 8BITMIME")
		case "STARTTLS":
			if c.cert == nil {
				reply("502 5.5.1 不支持 STARTTLS")
				continue
			}
			reply("220 2.0.0 可以开始 TLS")
			tlsConn := tls.Server(conn, &tls.Config{
				Certificates: []tls.Certificate{*c.cert},
				MinVersion:   tls.VersionTLS12,
			})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			// After the upgrade the session restarts: the client sends EHLO again.
			conn = tlsConn
			tp = textproto.NewReader(bufio.NewReader(conn))
			cur = capturedMail{}
		case "AUTH":
			reply("235 2.7.0 认证成功")
		case "HELO":
			reply("250 127.0.0.1")
		case "MAIL":
			cur.from = envelopeAddr(arg, "FROM:")
			reply("250 2.1.0 Ok")
		case "RCPT":
			cur.rcpts = append(cur.rcpts, envelopeAddr(arg, "TO:"))
			reply("250 2.1.5 Ok")
		case "DATA":
			reply("354 请开始投递")
			data, err := readData(tp)
			if err != nil {
				return
			}
			cur.data = data
			c.mails <- cur
			cur = capturedMail{}
			reply("250 2.0.0 Ok")
		case "RSET":
			cur = capturedMail{}
			reply("250 2.0.0 Ok")
		case "NOOP":
			reply("250 2.0.0 Ok")
		case "QUIT":
			if c.quitReply != "" {
				reply(c.quitReply)
				return
			}
			reply("221 2.0.0 Bye")
			return
		default:
			reply("502 5.5.2 未实现的命令")
		}
	}
}

// readData reads the DATA segment until a lone "."; leading dot-escaping is
// undone per SMTP rules.
func readData(tp *textproto.Reader) (string, error) {
	var b strings.Builder
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return "", err
		}
		if line == "." {
			return b.String(), nil
		}
		if strings.HasPrefix(line, "..") {
			line = line[1:]
		}
		b.WriteString(line)
		b.WriteString("\r\n")
	}
}

// envelopeAddr extracts the address from arguments like "FROM:<a@b> SIZE=1".
func envelopeAddr(arg, prefix string) string {
	if len(arg) < len(prefix) || !strings.EqualFold(arg[:len(prefix)], prefix) {
		return ""
	}
	rest := strings.TrimSpace(arg[len(prefix):])
	rest = strings.TrimPrefix(rest, "<")
	if i := strings.Index(rest, ">"); i >= 0 {
		rest = rest[:i]
	}
	return strings.TrimSpace(rest)
}

// decodeHeader decodes an RFC 2047 encoded header value.
func decodeHeader(t *testing.T, raw string) string {
	t.Helper()
	dec := new(mime.WordDecoder)
	out, err := dec.DecodeHeader(raw)
	if err != nil {
		t.Fatalf("解码头部 %q 失败: %v", raw, err)
	}
	return out
}

func testSender(c *smtpCatcher) *mailer.Sender {
	return &mailer.Sender{Config: mailer.Config{
		Host: c.host(),
		Port: c.port(),
		From: "daedalus@example.com",
		To:   []string{"ops@example.com", "oncall@example.com"},
	}}
}

// selfSignedCertIn generates a self-signed certificate for 127.0.0.1 and writes
// it into dir to serve as the root pool.
func selfSignedCertIn(t *testing.T, dir string) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签证书失败: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("序列化私钥失败: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("加载自签证书失败: %v", err)
	}

	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatalf("写临时 CA 失败: %v", err)
	}
	return cert, caPath
}

func TestSender_Send_DeliversSubjectBodyRecipients(t *testing.T) {
	catcher := startSMTPCatcher(t)
	s := testSender(catcher)

	subject := "[Daedalus] lab-a 巡检：新增 1 · 恶化 0 · 恢复 0"
	// Body contains a lone dot line and a dot-prefixed line: delivery must preserve
	// them verbatim instead of treating them as the DATA terminator.
	body := "== 新增 (1) ==\n\n* disk-health [warning] /tmp 使用率 92%\n  证据原文:\n" +
		"Filesystem      Size  Used Avail Use% Mounted on\n/dev/vdb1       40G   37G  3.0G  92% /tmp\n.\n..hidden\n"

	if err := s.Send(context.Background(), subject, body); err != nil {
		t.Fatalf("投递失败: %v", err)
	}

	got, ok := catcher.received()
	if !ok {
		t.Fatalf("SMTP 抓取器没收到邮件,见过的命令: %v", catcher.commands())
	}

	if decoded := decodeHeader(t, got.header(t, "Subject")); decoded != subject {
		t.Errorf("主题 = %q,期望 %q", decoded, subject)
	}
	if gotBody := got.body(t); !strings.Contains(gotBody, body) {
		t.Errorf("正文没有原样到达\n期望包含:\n%s\n实际正文:\n%s", body, gotBody)
	}
	for _, rcpt := range s.Config.To {
		if !slices.Contains(got.rcpts, rcpt) {
			t.Errorf("RCPT TO 缺 %q,实际 %v", rcpt, got.rcpts)
		}
	}
	if !strings.Contains(got.from, s.Config.From) {
		t.Errorf("MAIL FROM = %q,期望含 %q", got.from, s.Config.From)
	}
	if toHeader := got.header(t, "To"); !strings.Contains(toHeader, "ops@example.com") {
		t.Errorf("To 头部 = %q,期望列出收件人", toHeader)
	}
}

func TestSender_Send_DialErrorIsNotSwallowed(t *testing.T) {
	// Grab a port then release it: no SMTP server will listen there.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("占端口失败: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	s := &mailer.Sender{Config: mailer.Config{
		Host: "127.0.0.1",
		Port: port,
		From: "daedalus@example.com",
		To:   []string{"ops@example.com"},
	}}
	if err := s.Send(context.Background(), "主题", "正文"); err == nil {
		t.Fatal("连不上 SMTP 时应返回错误,实际返回 nil")
	}
}

func TestSender_Send_RefusesStartTLSWhenServerCannot(t *testing.T) {
	catcher := startSMTPCatcher(t)
	s := testSender(catcher)
	s.Config.StartTLS = true // catcher does not advertise STARTTLS: must refuse plaintext delivery, not accommodate it

	err := s.Send(context.Background(), "主题", "正文")
	if err == nil {
		t.Fatal("服务器不支持 STARTTLS 时应返回错误,实际返回 nil")
	}
	if !strings.Contains(err.Error(), "STARTTLS") {
		t.Errorf("错误应点明 STARTTLS,实际: %v", err)
	}
	if got, ok := catcher.received(); ok {
		t.Errorf("被拒的投递不该送达,实际收到 %+v", got)
	}
}

func TestSender_Send_RejectsIncompleteConfig(t *testing.T) {
	cases := map[string]mailer.Config{
		"缺 host":  {Port: 25, From: "a@example.com", To: []string{"b@example.com"}},
		"缺端口":     {Host: "127.0.0.1", From: "a@example.com", To: []string{"b@example.com"}},
		"缺发件人":    {Host: "127.0.0.1", Port: 25, To: []string{"b@example.com"}},
		"缺收件人":    {Host: "127.0.0.1", Port: 25, From: "a@example.com"},
		"发件人不是邮箱": {Host: "127.0.0.1", Port: 25, From: "not-an-address", To: []string{"b@example.com"}},
		"收件人不是邮箱": {Host: "127.0.0.1", Port: 25, From: "a@example.com", To: []string{"not-an-address"}},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			c := cfg
			s := &mailer.Sender{Config: c}
			if err := s.Send(context.Background(), "主题", "正文"); err == nil {
				t.Fatalf("配置 %+v 应被拒,实际返回 nil", c)
			}
		})
	}
}

func TestSender_Send_RejectsHeaderInjection(t *testing.T) {
	catcher := startSMTPCatcher(t)
	s := testSender(catcher)
	if err := s.Send(context.Background(), "主题\r\nBcc: evil@example.com", "正文"); err == nil {
		t.Fatal("主题里的换行应被拒,实际返回 nil")
	}
}

// STARTTLS + auth is the real shape of the production path (port 587): credentials
// go out only after the upgrade succeeds and the mail arrives over TLS.
func TestSender_Send_StartTLSAndAuth(t *testing.T) {
	catcher := startTLSMTPCatcher(t)
	s := testSender(catcher)
	s.Config.StartTLS = true
	s.Config.Username = "daedalus"
	s.Config.Password = "secret"

	subject := "[Daedalus] lab-a 巡检：新增 1 · 恶化 0 · 恢复 0"
	if err := s.Send(context.Background(), subject, "正文"); err != nil {
		t.Fatalf("STARTTLS 投递失败: %v", err)
	}

	got, ok := catcher.received()
	if !ok {
		t.Fatalf("SMTP 抓取器没收到邮件,见过的命令: %v", catcher.commands())
	}
	if decoded := decodeHeader(t, got.header(t, "Subject")); decoded != subject {
		t.Errorf("主题 = %q,期望 %q", decoded, subject)
	}
	if !slices.Contains(catcher.commands(), "STARTTLS") {
		t.Errorf("投递应走过 STARTTLS,实际命令: %v", catcher.commands())
	}
	if slices.Index(catcher.commands(), "STARTTLS") > slices.Index(catcher.commands(), "AUTH") {
		t.Errorf("STARTTLS 必须先于 AUTH(否则凭据会明文上线),实际命令: %v", catcher.commands())
	}
	if !slices.Contains(catcher.commands(), "AUTH") {
		t.Errorf("配了凭据就应认证,实际命令: %v", catcher.commands())
	}
	// AUTH must follow STARTTLS: reversing the order sends credentials in plaintext.
	cmds := catcher.commands()
	startTLS, auth := slices.Index(cmds, "STARTTLS"), slices.Index(cmds, "AUTH")
	if startTLS < 0 || auth < 0 || auth < startTLS {
		t.Errorf("AUTH 必须发生在 STARTTLS 之后,实际命令: %v", cmds)
	}
}

// Non-loopback host + plaintext + credentials = refused: credentials must not travel in the clear.
func TestSender_Send_RefusesPlaintextCredentials(t *testing.T) {
	s := &mailer.Sender{Config: mailer.Config{
		Host:     "smtp.example.com",
		Port:     25,
		Username: "daedalus",
		Password: "secret",
		From:     "daedalus@example.com",
		To:       []string{"ops@example.com"},
	}}
	err := s.Send(context.Background(), "主题", "正文")
	if err == nil {
		t.Fatal("明文链路上的凭据应被拒,实际返回 nil")
	}
	if !strings.Contains(err.Error(), "凭据") {
		t.Errorf("错误应点明拒绝投递凭据,实际: %v", err)
	}
}

// QUIT failing after a successful DATA close: the message has already been accepted,
// so delivery must count as a success — returning an error makes the caller resend
// the notification and the recipient gets it twice.
func TestSender_Send_QuitFailureAfterDeliveryIsNotAnError(t *testing.T) {
	catcher := startSMTPCatcher(t)
	catcher.quitReply = "500 5.5.1 不聊了"

	s := &mailer.Sender{Config: mailer.Config{
		Host: catcher.host(),
		Port: catcher.port(),
		From: "patrol@example.com",
		To:   []string{"ops@example.com"},
	}}
	if err := s.Send(context.Background(), "主题", "正文"); err != nil {
		t.Fatalf("DATA 已收尾,QUIT 失败不应算投递失败: %v", err)
	}
	got, ok := catcher.received()
	if !ok {
		t.Fatal("抓取器没收到邮件")
	}
	if !strings.Contains(got.data, "正文") {
		t.Errorf("邮件正文缺内容:\n%s", got.data)
	}
}
