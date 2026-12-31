// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package smtp_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net"
	"net/mail"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/domain/entity"
	"github.com/openbkn-ai/bkn-foundry/bkn-notify/server/drivenadapter/smtp"
)

// fakeServer speaks just enough SMTP for one message, answering RCPT with
// rcptReply, and hands over the data it received.
func fakeServer(t *testing.T, rcptReply string) (int, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	data := make(chan string, 1)
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = connection.Close() }()
		reader := bufio.NewReader(connection)
		say := func(line string) { _, _ = io.WriteString(connection, line+"\r\n") }
		say("220 fake")
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			switch command := strings.ToUpper(line[:4]); command {
			case "RCPT":
				say(rcptReply)
			case "DATA":
				say("354 go on")
				var message strings.Builder
				for {
					line, err := reader.ReadString('\n')
					if err != nil || line == ".\r\n" {
						break
					}
					message.WriteString(line)
				}
				data <- message.String()
				say("250 taken")
			case "QUIT":
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	n, _ := strconv.Atoi(port)
	return n, data
}

func send(t *testing.T, port int, message entity.Message) error {
	t.Helper()
	email, err := smtp.New(smtp.Config{Host: "127.0.0.1", Port: port, From: "OpenBKN <no-reply@example.com>"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return email.Send(ctx, "u1@example.com", message)
}

func TestSendKeepsTitleOutOfTheHeaders(t *testing.T) {
	port, data := fakeServer(t, "250 ok")
	err := send(t, port, entity.Message{
		Title: "新的权限申请\r\nBcc: other@example.com", Link: "https://studio.example.com/x?id=1", Button: "打开",
	})
	if err != nil {
		t.Fatal(err)
	}
	received, err := mail.ReadMessage(strings.NewReader(<-data))
	if err != nil {
		t.Fatal(err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(received.Header.Get("Subject"))
	if err != nil || subject != "新的权限申请  Bcc: other@example.com" || received.Header.Get("Bcc") != "" {
		t.Fatalf("subject %q, %v; bcc %q", subject, err, received.Header.Get("Bcc"))
	}
	body, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, received.Body))
	if err != nil || string(body) != subject+"\r\n\r\n打开: https://studio.example.com/x?id=1\r\n" {
		t.Fatalf("body %q, %v", body, err)
	}
}

func TestOnlyARefusedRecipientIsPermanent(t *testing.T) {
	for reply, permanent := range map[string]bool{"550 no such user": true, "451 later": false} {
		port, _ := fakeServer(t, reply)
		err := send(t, port, entity.Message{Title: "t", Link: "https://studio.example.com/", Button: "Open"})
		if err == nil || errors.Is(err, entity.ErrPermanent) != permanent {
			t.Errorf("%s: %v", reply, err)
		}
	}
}
