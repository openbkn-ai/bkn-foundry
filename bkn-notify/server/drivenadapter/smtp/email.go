// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package smtp sends notifications by email.
package smtp

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/port/driven"
)

// implicitTLSPort speaks TLS from the first byte; other ports upgrade with
// STARTTLS when the server offers it.
const implicitTLSPort = 465

// Config is the SMTP server and the sender address.
type Config struct {
	Host     string
	Port     int
	User     string
	Password string
	From     string
}

// Email is the email channel.
type Email struct {
	config Config
	from   *mail.Address
}

var _ driven.Channel = (*Email)(nil)

// New returns the channel; From is an address, with or without a name.
func New(config Config) (*Email, error) {
	from, err := mail.ParseAddress(config.From)
	if err != nil {
		return nil, fmt.Errorf("sender address: %w", err)
	}
	return &Email{config: config, from: from}, nil
}

func (e *Email) Name() entity.Channel { return entity.ChannelEmail }

func (e *Email) Address(contact entity.Contact) string { return contact.Email }

// Send delivers one plain-text message. Only a refused recipient is
// permanent; a wrong server setting can be put right while the send waits.
func (e *Email) Send(ctx context.Context, address string, message entity.Message) error {
	to, err := mail.ParseAddress(address)
	if err != nil {
		return fmt.Errorf("recipient address is not valid: %w", entity.ErrPermanent)
	}
	server := net.JoinHostPort(e.config.Host, strconv.Itoa(e.config.Port))
	connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", server)
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		if err := connection.SetDeadline(deadline); err != nil {
			return err
		}
	}
	tlsConfig := &tls.Config{ServerName: e.config.Host, MinVersion: tls.VersionTLS12}
	if e.config.Port == implicitTLSPort {
		connection = tls.Client(connection, tlsConfig)
	}
	client, err := smtp.NewClient(connection, e.config.Host)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(tlsConfig); err != nil {
			return err
		}
	}
	if e.config.User != "" {
		// PlainAuth refuses to send the password over an unencrypted
		// connection to any host but this one.
		if err := client.Auth(smtp.PlainAuth("", e.config.User, e.config.Password, e.config.Host)); err != nil {
			return err
		}
	}
	if err := client.Mail(e.from.Address); err != nil {
		return err
	}
	if err := client.Rcpt(to.Address); err != nil {
		var reply *textproto.Error
		if errors.As(err, &reply) && reply.Code >= 500 {
			return fmt.Errorf("recipient refused: %w: %w", err, entity.ErrPermanent)
		}
		return err
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := writer.Write(e.compose(to, message)); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	// The server has taken the message; a failing goodbye changes nothing.
	_ = client.Quit()
	return nil
}

// compose writes the mail: the title as subject and first line, then the
// link. Plain text, so markup in a title is shown, not run.
func (e *Email) compose(to *mail.Address, message entity.Message) []byte {
	title := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, message.Title)
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	_, domain, _ := strings.Cut(e.from.Address, "@")
	var mailText strings.Builder
	for _, header := range [][2]string{
		{"From", e.from.String()},
		{"To", to.String()},
		{"Subject", mime.BEncoding.Encode("utf-8", title)},
		{"Date", time.Now().Format(time.RFC1123Z)},
		{"Message-ID", "<" + hex.EncodeToString(id) + "@" + domain + ">"},
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"},
		{"Content-Transfer-Encoding", "base64"},
	} {
		mailText.WriteString(header[0] + ": " + header[1] + "\r\n")
	}
	mailText.WriteString("\r\n")
	body := base64.StdEncoding.EncodeToString([]byte(title + "\r\n\r\n" + message.Button + ": " + message.Link + "\r\n"))
	for len(body) > 76 {
		mailText.WriteString(body[:76] + "\r\n")
		body = body[76:]
	}
	mailText.WriteString(body + "\r\n")
	return []byte(mailText.String())
}
