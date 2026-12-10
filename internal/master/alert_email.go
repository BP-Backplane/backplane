package master

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/url"
	"strings"
	"time"
)

// AlertSMTPConfig configures the single operator-managed relay for alert email.
type AlertSMTPConfig struct {
	Relay    string // smtp://host:port for STARTTLS, smtps://host:port for implicit TLS
	From     string
	Username string
	Password string
}

func validAlertMailbox(address string) bool {
	parsed, err := mail.ParseAddress(address)
	return err == nil && parsed.Address == address && !strings.ContainsAny(address, "\r\n")
}

func alertEmailMessage(from, to string, message webhookMessage) string {
	var body strings.Builder
	fmt.Fprintf(&body, "From: %s\r\nTo: %s\r\nSubject: %s\r\n", from, to, mime.QEncoding.Encode("utf-8", message.Title))
	body.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	writer := quotedprintable.NewWriter(&body)
	_, _ = writer.Write([]byte(message.Text))
	_ = writer.Close()
	return body.String()
}

func (cfg AlertSMTPConfig) deliver(ctx context.Context, recipient string, message webhookMessage) error {
	if cfg.Relay == "" {
		return errors.New("Master 尚未配置 SMTP 中继") //nolint:staticcheck // ST1005: 以专有名词 Master 开头
	}
	if !validAlertMailbox(cfg.From) || !validAlertMailbox(recipient) {
		return errors.New("SMTP 发件地址或收件地址无效")
	}
	relay, err := url.Parse(cfg.Relay)
	if err != nil || (relay.Scheme != "smtp" && relay.Scheme != "smtps") || relay.User != nil ||
		relay.Hostname() == "" || relay.Port() == "" || relay.Path != "" || relay.RawQuery != "" || relay.Fragment != "" {
		return errors.New("SMTP 中继需使用 smtp://host:port 或 smtps://host:port")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", relay.Host)
	if err != nil {
		return errors.New("连接 SMTP 中继失败")
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	tlsConfig := &tls.Config{ServerName: relay.Hostname(), MinVersion: tls.VersionTLS12}
	transport := conn
	if relay.Scheme == "smtps" {
		transport = tls.Client(conn, tlsConfig)
	}
	client, err := smtp.NewClient(transport, relay.Hostname())
	if err != nil {
		return errors.New("SMTP 中继握手失败")
	}
	defer func() { _ = client.Close() }()
	if relay.Scheme == "smtp" {
		if err := client.StartTLS(tlsConfig); err != nil {
			return errors.New("SMTP STARTTLS 握手失败")
		}
	}
	if cfg.Username != "" {
		if err := client.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, relay.Hostname())); err != nil {
			return errors.New("SMTP 中继认证失败")
		}
	}
	if err := client.Mail(cfg.From); err != nil {
		return errors.New("SMTP 中继拒绝发件地址")
	}
	if err := client.Rcpt(recipient); err != nil {
		return errors.New("SMTP 中继拒绝收件地址")
	}
	data, err := client.Data()
	if err != nil {
		return errors.New("SMTP 中继拒绝邮件内容")
	}
	if _, err := fmt.Fprint(data, alertEmailMessage(cfg.From, recipient, message)); err != nil {
		return errors.New("向 SMTP 中继写入邮件失败")
	}
	if err := data.Close(); err != nil {
		return errors.New("SMTP 中继未接收邮件")
	}
	_ = client.Quit()
	return nil
}
