// mailer.go delivers one email to an SMTP server using the standard library.
//
// Delivery only: no retry, no queue, no disk persistence — failures are returned
// as-is and the caller decides whether to audit or resend next round. Credentials
// never come from config files; the wiring layer reads them from systemd
// LoadCredential and fills in Config.
package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// dialTimeout is both the dial timeout and the read/write deadline for the whole
// SMTP session: SMTP has no ctx, so with only a dial timeout a peer that stays
// silent during DATA would hang the round forever.
const dialTimeout = 30 * time.Second

// Config holds every parameter needed for one delivery.
//
// StartTLS true means "must upgrade to TLS": if the server does not support it,
// fail rather than fall back to plaintext delivery.
type Config struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
	To       []string
	StartTLS bool
}

// Sender delivers mail according to Config. The zero value is unusable: at least
// Host / Port / From / To must be filled in.
type Sender struct {
	Config Config
}

// Send delivers one email. Any delivery failure returns an error; callers must
// not swallow it as success.
//
// ctx controls cancellation and deadline while connecting; the SMTP session
// itself stops observing ctx once connected and relies on the connection deadline.
func (s *Sender) Send(ctx context.Context, subject, body string) error {
	from, to, err := s.Config.envelope()
	if err != nil {
		return err
	}
	if err := s.Config.checkCredentials(); err != nil {
		return err
	}
	if strings.ContainsAny(subject, "\r\n") {
		return errors.New("邮件主题不能含换行(会被当成头注入)")
	}

	addr := net.JoinHostPort(s.Config.Host, strconv.Itoa(s.Config.Port))
	conn, err := dial(ctx, addr)
	if err != nil {
		return fmt.Errorf("连接 SMTP 服务器 %s 失败: %w", addr, err)
	}
	defer conn.Close()

	client, err := smtp.NewClient(conn, s.Config.Host)
	if err != nil {
		return fmt.Errorf("SMTP 握手失败: %w", err)
	}
	if err := startTLS(client, s.Config); err != nil {
		return err
	}
	if err := authenticate(client, s.Config); err != nil {
		return err
	}
	if err := client.Mail(from); err != nil {
		return fmt.Errorf("SMTP MAIL FROM 失败: %w", err)
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("SMTP RCPT TO %s 失败: %w", rcpt, err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA 失败: %w", err)
	}
	if _, err := w.Write(message(s.Config, from, to, subject, body)); err != nil {
		return fmt.Errorf("SMTP 写入正文失败: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("SMTP 结束投递失败: %w", err)
	}
	// A successful DATA close means the peer has accepted the message. QUIT only
	// ends the session; its failure must not turn "delivered" into an error —
	// callers would resend and the recipient would get duplicate notifications.
	_ = client.Quit()
	return nil
}

// envelope validates and normalizes sender and recipient addresses.
//
// Addresses use only mail.Address.Address: putting a display-name form verbatim
// into MAIL FROM makes anti-spam gateways reject it, and the delivery layer should
// not choose display names for callers either.
func (c Config) envelope() (string, []string, error) {
	if c.Host == "" {
		return "", nil, errors.New("SMTP 配置缺少 host")
	}
	if c.Port <= 0 || c.Port > 65535 {
		return "", nil, fmt.Errorf("SMTP 配置的端口 %d 非法", c.Port)
	}
	from, err := parseAddress(c.From)
	if err != nil {
		return "", nil, fmt.Errorf("SMTP 发件人地址非法: %w", err)
	}
	if len(c.To) == 0 {
		return "", nil, errors.New("SMTP 配置缺少收件人")
	}
	to := make([]string, 0, len(c.To))
	for _, rcpt := range c.To {
		addr, err := parseAddress(rcpt)
		if err != nil {
			return "", nil, fmt.Errorf("SMTP 收件人地址非法: %w", err)
		}
		to = append(to, addr)
	}
	return from, to, nil
}

// parseAddress validates one address; empty or newline-bearing addresses are rejected.
func parseAddress(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("地址为空")
	}
	if strings.ContainsAny(raw, "\r\n") {
		return "", errors.New("地址含换行")
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil {
		return "", err
	}
	return addr.Address, nil
}

// dial connects to the SMTP server and applies ctx's deadline to the connection.
func dial(ctx context.Context, addr string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: dialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(dialTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// startTLS decides whether to upgrade to TLS according to config. When TLS is
// required but the server does not support it, fail: neither credentials nor body
// may go out in plaintext as a "fallback".
func startTLS(client *smtp.Client, cfg Config) error {
	supported, _ := client.Extension("STARTTLS")
	if !cfg.StartTLS {
		return nil
	}
	if !supported {
		return fmt.Errorf("SMTP 服务器 %s 不支持 STARTTLS,拒绝明文投递", cfg.Host)
	}
	if err := client.StartTLS(&tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}); err != nil {
		return fmt.Errorf("SMTP STARTTLS 握手失败: %w", err)
	}
	return nil
}

// checkCredentials rejects the "plaintext link + credentials" combination before
// connecting: credentials must not travel in the clear. Loopback hosts are allowed,
// matching net/smtp PlainAuth's boundary (a local target is a common test shape).
func (c Config) checkCredentials() error {
	if c.Username == "" || c.StartTLS || isLoopback(c.Host) {
		return nil
	}
	return fmt.Errorf("SMTP 主机 %s 不是本机回环且未启用 starttls,拒绝明文投递凭据", c.Host)
}

// authenticate logs in with the configured credentials. Without a username there is
// no auth (passwordless delivery is a common shape).
func authenticate(client *smtp.Client, cfg Config) error {
	if cfg.Username == "" {
		return nil
	}
	supported, _ := client.Extension("AUTH")
	if !supported {
		return fmt.Errorf("SMTP 服务器 %s 不支持 AUTH,无法用配置的凭据登录", cfg.Host)
	}
	if err := client.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
		return fmt.Errorf("SMTP 认证失败: %w", err)
	}
	return nil
}

// isLoopback reports whether host is loopback. Plaintext delivery to loopback is a
// common test shape.
func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// message builds an RFC 5322 email: headers + blank line + body.
//
// The body goes in byte-for-byte: the SMTP transport handles line endings and dot
// escaping, and nothing is rewritten here.
func message(cfg Config, from string, to []string, subject, body string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(to, ", "))
	fmt.Fprintf(&b, "Subject: %s\r\n", encodeHeader(subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	b.WriteString("\r\n")
	b.WriteString(body)
	return []byte(b.String())
}

// encodeHeader RFC 2047-encodes non-ASCII header values; pure ASCII stays verbatim
// for readability.
func encodeHeader(v string) string {
	if isASCII(v) {
		return v
	}
	return mime.QEncoding.Encode("UTF-8", v)
}

// isASCII reports whether s consists only of ASCII bytes (pure ASCII headers are
// left unencoded for readability).
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
