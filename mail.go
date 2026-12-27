// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 kept contributors

package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"html"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// smtpTimeout bounds one whole delivery, so a mail server that stops answering
// fails that message instead of stalling the campaign.
var smtpTimeout = 60 * time.Second

var varRe = regexp.MustCompile(`\{\{\s*([A-Za-z0-9_.-]+)\s*\}\}`)

// render replaces {{var}} placeholders. Unknown variables become empty.
// When escapeHTML is set, values are HTML-escaped (for the HTML part).
func render(tpl string, vars map[string]string, escapeHTML bool) string {
	return varRe.ReplaceAllStringFunc(tpl, func(m string) string {
		v := vars[varRe.FindStringSubmatch(m)[1]]
		if escapeHTML {
			return html.EscapeString(v)
		}
		return v
	})
}

// contactVars are the variables available to a template for one contact:
// every attribute, plus email, name and unsubscribe_url (which win).
func contactVars(c Contact, unsubURL string) map[string]string {
	vars := map[string]string{}
	for k, v := range c.Attributes {
		vars[k] = v
	}
	vars["email"] = c.Email
	vars["name"] = c.Name
	vars["unsubscribe_url"] = unsubURL
	return vars
}

// unsubToken is "<contactID>-<hmac>", so links need no lookup table.
func unsubToken(secret, contactID string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(contactID))
	return contactID + "-" + hex.EncodeToString(m.Sum(nil))[:32]
}

func parseUnsubToken(secret, token string) (string, bool) {
	id, _, ok := strings.Cut(token, "-")
	if !ok || id == "" {
		return "", false
	}
	return id, hmac.Equal([]byte(unsubToken(secret, id)), []byte(token))
}

// Message is a rendered email ready to send.
type Message struct {
	From, To, Subject, Text, HTML, UnsubscribeURL string
}

// Bytes builds an RFC 5322 message, multipart/alternative when both
// text and HTML are present.
func (m Message) Bytes() ([]byte, error) {
	var buf bytes.Buffer
	h := func(k, v string) { fmt.Fprintf(&buf, "%s: %s\r\n", k, v) }
	host := "kept.local"
	if a, err := mail.ParseAddress(m.From); err == nil {
		if _, d, ok := strings.Cut(a.Address, "@"); ok {
			host = d
		}
	}
	from := m.From
	if a, err := mail.ParseAddress(from); err == nil {
		from = a.String() // encodes a non-ASCII display name
	}
	h("From", from)
	h("To", m.To)
	h("Subject", mime.QEncoding.Encode("utf-8", oneLine(m.Subject)))
	h("Date", time.Now().UTC().Format(time.RFC1123Z))
	h("Message-ID", "<"+randHex(12)+"@"+host+">")
	h("MIME-Version", "1.0")
	if m.UnsubscribeURL != "" {
		h("List-Unsubscribe", "<"+m.UnsubscribeURL+">")
		h("List-Unsubscribe-Post", "List-Unsubscribe=One-Click")
	}
	part := func(w *bytes.Buffer, body string) error {
		qp := quotedprintable.NewWriter(w)
		if _, err := qp.Write([]byte(body)); err != nil {
			return err
		}
		return qp.Close()
	}
	switch {
	case m.Text != "" && m.HTML != "":
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		h("Content-Type", `multipart/alternative; boundary="`+mw.Boundary()+`"`)
		buf.WriteString("\r\n")
		for _, p := range []struct{ ct, s string }{{"text/plain", m.Text}, {"text/html", m.HTML}} {
			pw, err := mw.CreatePart(textproto.MIMEHeader{
				"Content-Type":              {p.ct + "; charset=utf-8"},
				"Content-Transfer-Encoding": {"quoted-printable"},
			})
			if err != nil {
				return nil, err
			}
			var pb bytes.Buffer
			if err := part(&pb, p.s); err != nil {
				return nil, err
			}
			pw.Write(pb.Bytes())
		}
		mw.Close()
		buf.Write(body.Bytes())
	default:
		ct, s := "text/plain", m.Text
		if m.Text == "" {
			ct, s = "text/html", m.HTML
		}
		h("Content-Type", ct+"; charset=utf-8")
		h("Content-Transfer-Encoding", "quoted-printable")
		buf.WriteString("\r\n")
		if err := part(&buf, s); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

func oneLine(s string) string { return strings.NewReplacer("\r", " ", "\n", " ").Replace(s) }

// Sender delivers one message.
type Sender interface {
	Send(from, to string, msg []byte) error
}

// SMTPSender sends over SMTP. Port 465 uses implicit TLS; other ports
// use STARTTLS when the server offers it. Auth is PLAIN when User is set.
type SMTPSender struct {
	Host string
	Port int
	User string
	Pass string
}

func (s SMTPSender) Send(from, to string, msg []byte) error {
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	envFrom := from
	if a, err := mail.ParseAddress(from); err == nil {
		envFrom = a.Address
	}
	var auth smtp.Auth
	if s.User != "" {
		auth = smtp.PlainAuth("", s.User, s.Pass, s.Host)
	}
	d := &net.Dialer{Timeout: smtpTimeout}
	tlsConf := &tls.Config{ServerName: s.Host}
	var conn net.Conn
	var err error
	if s.Port == 465 {
		conn, err = tls.DialWithDialer(d, "tcp", addr, tlsConf)
	} else {
		conn, err = d.Dial("tcp", addr)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(smtpTimeout)); err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		return err
	}
	defer c.Close()
	if s.Port != 465 {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsConf); err != nil {
				return err
			}
		}
	}
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(envFrom); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
