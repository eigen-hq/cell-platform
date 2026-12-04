package keycloak

import (
	"context"
	"net/http"
	"strconv"

	"github.com/eigen-hq/eigen-platform/internal/cell"
)

// System mail and invites (E-79). The cell sends mail through an SMTP
// server the admin sets; the realm holds its settings and sends the
// invites with them.

// Mail is the SMTP server the cell sends through; Keycloak never returns
// its password.
type Mail = cell.Mail

// smtp is the realm's smtpServer: every value a string.
type smtp struct {
	Host     string `json:"host,omitempty"`
	Port     string `json:"port,omitempty"`
	From     string `json:"from,omitempty"`
	SSL      string `json:"ssl,omitempty"`
	StartTLS string `json:"starttls,omitempty"`
	Auth     string `json:"auth,omitempty"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}

// GetMail returns the mail settings, or nil before an admin set them.
func (c *Client) GetMail(ctx context.Context) (*Mail, error) {
	var realm struct {
		SMTP smtp `json:"smtpServer"`
	}
	if err := c.do(ctx, http.MethodGet, "", nil, &realm); err != nil || realm.SMTP.Host == "" {
		return nil, err
	}
	port, _ := strconv.Atoi(realm.SMTP.Port)
	s := realm.SMTP
	return &Mail{Host: s.Host, Port: port, Username: s.User, From: s.From, TLS: s.SSL == "true"}, nil
}

// SetMail replaces the mail settings.
func (c *Client) SetMail(ctx context.Context, m Mail) error {
	s := smtp{Host: m.Host, Port: strconv.Itoa(m.Port), From: m.From, SSL: strconv.FormatBool(m.TLS),
		StartTLS: strconv.FormatBool(!m.TLS && !m.Own()), Auth: strconv.FormatBool(m.Username != "")}
	if m.Username != "" {
		s.User, s.Password = m.Username, m.Password
	}
	return c.do(ctx, http.MethodPut, "", map[string]any{"smtpServer": s}, nil)
}
