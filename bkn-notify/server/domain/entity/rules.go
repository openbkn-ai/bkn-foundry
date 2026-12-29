// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package entity

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

// Limits of a notification. Text limits count characters, the others bytes.
const (
	MaxRecipientID   = 128
	MaxSource        = 64
	MaxKind          = 128
	MaxDedupKey      = 191
	MaxParamsBytes   = 4 << 10
	MaxFallbackTitle = 200
	MaxLink          = 1024
	MaxActions       = 2
	MaxActionID      = 64
	MaxFallbackLabel = 20
	MaxActionsBytes  = 2 << 10
	MaxRecipients    = 100
	MaxBatchIDs      = 100
	MaxPageLimit     = 100
	MaxKeyword       = 100 // characters
	DefaultPageLimit = 50
	CountCap         = 100
)

// ValidationError names the field that broke a rule and why. Reason is a
// stable code, used in metrics and in the error response details.
type ValidationError struct {
	Field  string
	Reason string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("invalid %s: %s", e.Field, e.Reason)
}

// Reasons a field can be rejected for.
const (
	ReasonRequired  = "required"
	ReasonTooLong   = "too_long"
	ReasonTooMany   = "too_many"
	ReasonCharset   = "charset"
	ReasonNamespace = "namespace"
	ReasonLink      = "link"
	ReasonDuplicate = "duplicate"
	ReasonConflict  = "conflict"
	ReasonMalformed = "malformed"
)

func invalid(field, reason string) error {
	return &ValidationError{Field: field, Reason: reason}
}

// Validate checks a publication against the rules of every field and returns
// the first broken one.
func (p Publication) Validate() error {
	if err := ValidateSource(p.Source); err != nil {
		return err
	}
	if err := validateKind(p.Source, p.Kind); err != nil {
		return err
	}
	if err := ValidateDedupKey(p.DedupKey); err != nil {
		return err
	}
	if err := validateRecipients(p.Recipients, true); err != nil {
		return err
	}
	if err := validateParams(p.Params); err != nil {
		return err
	}
	if err := validateText("fallback_title", p.FallbackTitle, MaxFallbackTitle); err != nil {
		return err
	}
	if p.Link != "" {
		if err := ValidateLink(p.Link); err != nil {
			return invalid("link", ReasonLink)
		}
	}
	if len(p.Channels) > len(Channels) {
		return invalid("channels", ReasonTooMany)
	}
	for _, channel := range p.Channels {
		if !slices.Contains(Channels, channel) {
			return invalid("channels", ReasonMalformed)
		}
	}
	return validateActions(p.Actions)
}

// Validate checks a closing request.
func (c Closing) Validate() error {
	if err := ValidateSource(c.Source); err != nil {
		return err
	}
	if err := ValidateDedupKey(c.DedupKey); err != nil {
		return err
	}
	if c.Recipients == nil {
		return nil
	}
	return validateRecipients(c.Recipients, true)
}

// ValidateSource checks a publisher name: lowercase letters, digits and
// hyphens, as a Helm chart name.
func ValidateSource(source string) error {
	if source == "" {
		return invalid("source", ReasonRequired)
	}
	if len(source) > MaxSource {
		return invalid("source", ReasonTooLong)
	}
	if !lowerAlnum(source, "-") {
		return invalid("source", ReasonCharset)
	}
	return nil
}

func validateKind(source, kind string) error {
	if kind == "" {
		return invalid("kind", ReasonRequired)
	}
	if len(kind) > MaxKind {
		return invalid("kind", ReasonTooLong)
	}
	if !lowerAlnum(kind, "-_.") {
		return invalid("kind", ReasonCharset)
	}
	if !strings.HasPrefix(kind, source+".") || len(kind) == len(source)+1 {
		return invalid("kind", ReasonNamespace)
	}
	return nil
}

// ValidateDedupKey checks a dedup key: printable ASCII, at most 191 bytes.
func ValidateDedupKey(key string) error {
	if key == "" {
		return invalid("dedup_key", ReasonRequired)
	}
	if len(key) > MaxDedupKey {
		return invalid("dedup_key", ReasonTooLong)
	}
	if !printableASCII(key) {
		return invalid("dedup_key", ReasonCharset)
	}
	return nil
}

func validateRecipients(recipients []string, required bool) error {
	if len(recipients) == 0 {
		if required {
			return invalid("recipients", ReasonRequired)
		}
		return nil
	}
	if len(recipients) > MaxRecipients {
		return invalid("recipients", ReasonTooMany)
	}
	for _, id := range recipients {
		if id == "" {
			return invalid("recipients", ReasonRequired)
		}
		if len(id) > MaxRecipientID {
			return invalid("recipients", ReasonTooLong)
		}
		if !printableASCII(id) {
			return invalid("recipients", ReasonCharset)
		}
	}
	return nil
}

func validateParams(params map[string]string) error {
	if len(params) == 0 {
		return nil
	}
	encoded, err := json.Marshal(params)
	if err != nil {
		return invalid("params", ReasonCharset)
	}
	if len(encoded) > MaxParamsBytes {
		return invalid("params", ReasonTooLong)
	}
	for key, value := range params {
		if key == "" {
			return invalid("params", ReasonRequired)
		}
		if !utf8.ValidString(key) || !utf8.ValidString(value) {
			return invalid("params", ReasonCharset)
		}
	}
	return nil
}

func validateActions(actions []Action) error {
	if len(actions) == 0 {
		return nil
	}
	if len(actions) > MaxActions {
		return invalid("actions", ReasonTooMany)
	}
	seen := make(map[string]bool, len(actions))
	for _, action := range actions {
		if action.ID == "" {
			return invalid("actions.id", ReasonRequired)
		}
		if len(action.ID) > MaxActionID {
			return invalid("actions.id", ReasonTooLong)
		}
		if !lowerAlnum(action.ID, "-_") {
			return invalid("actions.id", ReasonCharset)
		}
		if seen[action.ID] {
			return invalid("actions.id", ReasonDuplicate)
		}
		seen[action.ID] = true
		if err := validateText("actions.fallback_label", action.FallbackLabel, MaxFallbackLabel); err != nil {
			return err
		}
		if action.Link == "" {
			return invalid("actions.link", ReasonRequired)
		}
		if err := ValidateLink(action.Link); err != nil {
			return invalid("actions.link", ReasonLink)
		}
	}
	encoded, err := json.Marshal(actions)
	if err != nil || len(encoded) > MaxActionsBytes {
		return invalid("actions", ReasonTooLong)
	}
	return nil
}

func validateText(field, text string, max int) error {
	if strings.TrimSpace(text) == "" {
		return invalid(field, ReasonRequired)
	}
	if !utf8.ValidString(text) {
		return invalid(field, ReasonCharset)
	}
	if utf8.RuneCountInString(text) > max {
		return invalid(field, ReasonTooLong)
	}
	return nil
}

// ValidateLink accepts only a Studio in-app path relative to the Studio route
// root: it starts with a single slash, has no scheme, backslash, control
// character or ".." path segment (also when percent-encoded), and is at most
// 1024 bytes.
func ValidateLink(link string) error {
	if len(link) > MaxLink {
		return invalid("link", ReasonTooLong)
	}
	if !strings.HasPrefix(link, "/") || strings.HasPrefix(link, "//") {
		return invalid("link", ReasonLink)
	}
	for i := 0; i < len(link); i++ {
		c := link[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return invalid("link", ReasonLink)
		}
	}
	if !utf8.ValidString(link) {
		return invalid("link", ReasonLink)
	}
	path := link
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	// An encoded slash may also turn the start into "//", another host once a
	// page decodes the path before navigating.
	if decoded, err := url.PathUnescape(path); err != nil || strings.HasPrefix(decoded, "//") {
		return invalid("link", ReasonLink)
	}
	for _, segment := range strings.Split(path, "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			return invalid("link", ReasonLink)
		}
		// An encoded slash may hide a ".." segment inside one raw segment.
		for _, part := range strings.Split(decoded, "/") {
			if part == ".." {
				return invalid("link", ReasonLink)
			}
		}
		for i := 0; i < len(decoded); i++ {
			if decoded[i] < 0x20 || decoded[i] == 0x7f || decoded[i] == '\\' {
				return invalid("link", ReasonLink)
			}
		}
	}
	return nil
}

// lowerAlnum reports whether s has only lowercase ASCII letters, digits and
// the characters in extra.
func lowerAlnum(s, extra string) bool {
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && !strings.ContainsRune(extra, r) {
			return false
		}
	}
	return true
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// UniqueRecipients drops repeated recipients, keeping the first occurrence.
func UniqueRecipients(recipients []string) []string {
	seen := make(map[string]bool, len(recipients))
	out := make([]string, 0, len(recipients))
	for _, id := range recipients {
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// ValidateSelection checks a batch selection. allowAll says whether the
// operation accepts "all"; needUntil says whether "all" needs an upper id.
func ValidateSelection(sel Selection, allowAll, needUntil bool) error {
	if sel.All {
		if !allowAll {
			return invalid("all", ReasonConflict)
		}
		if len(sel.IDs) > 0 {
			return invalid("ids", ReasonConflict)
		}
		if needUntil && sel.UntilID == 0 {
			return invalid("until_id", ReasonRequired)
		}
		return nil
	}
	if sel.UntilID != 0 {
		return invalid("until_id", ReasonConflict)
	}
	if len(sel.IDs) == 0 {
		return invalid("ids", ReasonRequired)
	}
	if len(sel.IDs) > MaxBatchIDs {
		return invalid("ids", ReasonTooMany)
	}
	return nil
}
