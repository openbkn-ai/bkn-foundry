// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

// Package locale holds the words bkn-notify itself puts into an outbound message.
package locale

import "strings"

// Words are the words of one language.
type Words struct {
	// Open is on the button that leads into the platform.
	Open string
	// More is the title of a digest; it takes the number of notifications.
	More string
}

// For returns the words of the locale: Chinese unless it is English.
func For(locale string) Words {
	if strings.HasPrefix(strings.ToLower(locale), "en") {
		return Words{Open: "Open", More: "%d more notifications"}
	}
	return Words{Open: "打开", More: "还有 %d 条通知"}
}
