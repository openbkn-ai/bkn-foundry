// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package notify

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// Limits of bkn-notify's internal API. They mirror the service's rules, which
// check every request again; text limits count characters, the others bytes.
const (
	maxRecipientID   = 128
	maxSource        = 64
	maxKind          = 128
	maxDedupKey      = 191
	maxParamsBytes   = 4 << 10
	maxParamValue    = 512
	maxFallbackTitle = 200
	maxLink          = 1024
	maxActions       = 2
	maxActionID      = 64
	maxFallbackLabel = 20
	maxActionsBytes  = 2 << 10
	maxRecipients    = 100
)

// invalidError names the field that broke a rule and why.
type invalidError struct {
	field  string
	reason string
}

func (e *invalidError) Error() string {
	return fmt.Sprintf("notify: invalid %s: %s", e.field, e.reason)
}

func invalid(field, reason string) error {
	return &invalidError{field: field, reason: reason}
}

// prepare cuts display text to its limit and checks every field. It returns
// a copy; n is not changed.
func prepare(source string, n Notification) (Notification, error) {
	n.FallbackTitle = truncate(n.FallbackTitle, maxFallbackTitle)
	if len(n.Params) > 0 {
		params := make(map[string]string, len(n.Params))
		for key, value := range n.Params {
			params[key] = truncate(value, maxParamValue)
		}
		n.Params = params
	}
	if len(n.Actions) > 0 {
		actions := make([]Action, len(n.Actions))
		for i, action := range n.Actions {
			action.FallbackLabel = truncate(action.FallbackLabel, maxFallbackLabel)
			actions[i] = action
		}
		n.Actions = actions
	}
	n.Recipients = append([]string(nil), n.Recipients...)

	if err := validateSource(source); err != nil {
		return n, err
	}
	if err := validateKind(source, n.Kind); err != nil {
		return n, err
	}
	if err := validateDedupKey(n.DedupKey); err != nil {
		return n, err
	}
	if err := validateRecipients(n.Recipients); err != nil {
		return n, err
	}
	if err := validateParams(n.Params); err != nil {
		return n, err
	}
	if err := validateText("fallback_title", n.FallbackTitle); err != nil {
		return n, err
	}
	if n.Link != "" {
		if err := validateLink(n.Link); err != nil {
			return n, invalid("link", "link")
		}
	}
	return n, validateActions(n.Actions)
}

// prepareClose checks a close request and returns the recipients to close
// for, nil meaning everyone.
func prepareClose(source, dedupKey string, opts []CloseOption) ([]string, error) {
	var o closeOptions
	for _, opt := range opts {
		opt(&o)
	}
	if err := validateSource(source); err != nil {
		return nil, err
	}
	if err := validateDedupKey(dedupKey); err != nil {
		return nil, err
	}
	if !o.only {
		return nil, nil
	}
	recipients := append([]string(nil), o.recipients...)
	return recipients, validateRecipients(recipients)
}

// truncate cuts s to max characters, the last one an ellipsis.
func truncate(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max-1]) + "…"
}

func validateSource(source string) error {
	if source == "" {
		return invalid("source", "required")
	}
	if len(source) > maxSource {
		return invalid("source", "too_long")
	}
	if !lowerAlnum(source, "-") {
		return invalid("source", "charset")
	}
	return nil
}

func validateKind(source, kind string) error {
	if kind == "" {
		return invalid("kind", "required")
	}
	if len(kind) > maxKind {
		return invalid("kind", "too_long")
	}
	if !lowerAlnum(kind, "-_.") {
		return invalid("kind", "charset")
	}
	if !strings.HasPrefix(kind, source+".") || len(kind) == len(source)+1 {
		return invalid("kind", "namespace")
	}
	return nil
}

func validateDedupKey(key string) error {
	if key == "" {
		return invalid("dedup_key", "required")
	}
	if len(key) > maxDedupKey {
		return invalid("dedup_key", "too_long")
	}
	if !printableASCII(key) {
		return invalid("dedup_key", "charset")
	}
	return nil
}

// validateRecipients checks each ID; there is no upper bound on the count,
// as more than 100 are sent in several requests.
func validateRecipients(recipients []string) error {
	if len(recipients) == 0 {
		return invalid("recipients", "required")
	}
	for _, id := range recipients {
		if id == "" {
			return invalid("recipients", "required")
		}
		if len(id) > maxRecipientID {
			return invalid("recipients", "too_long")
		}
		if !printableASCII(id) {
			return invalid("recipients", "charset")
		}
	}
	return nil
}

func validateParams(params map[string]string) error {
	if len(params) == 0 {
		return nil
	}
	for key, value := range params {
		if key == "" {
			return invalid("params", "required")
		}
		if !utf8.ValidString(key) || !utf8.ValidString(value) {
			return invalid("params", "charset")
		}
	}
	encoded, err := json.Marshal(params)
	if err != nil {
		return invalid("params", "charset")
	}
	if len(encoded) > maxParamsBytes {
		return invalid("params", "too_long")
	}
	return nil
}

func validateActions(actions []Action) error {
	if len(actions) == 0 {
		return nil
	}
	if len(actions) > maxActions {
		return invalid("actions", "too_many")
	}
	seen := make(map[string]bool, len(actions))
	for _, action := range actions {
		if action.ID == "" {
			return invalid("actions.id", "required")
		}
		if len(action.ID) > maxActionID {
			return invalid("actions.id", "too_long")
		}
		if !lowerAlnum(action.ID, "-_") {
			return invalid("actions.id", "charset")
		}
		if seen[action.ID] {
			return invalid("actions.id", "duplicate")
		}
		seen[action.ID] = true
		if err := validateText("actions.fallback_label", action.FallbackLabel); err != nil {
			return err
		}
		if action.Link == "" {
			return invalid("actions.link", "required")
		}
		if err := validateLink(action.Link); err != nil {
			return invalid("actions.link", "link")
		}
	}
	encoded, err := json.Marshal(wireActions(actions))
	if err != nil || len(encoded) > maxActionsBytes {
		return invalid("actions", "too_long")
	}
	return nil
}

// validateText checks display text that truncate has already cut.
func validateText(field, text string) error {
	if strings.TrimSpace(text) == "" {
		return invalid(field, "required")
	}
	if !utf8.ValidString(text) {
		return invalid(field, "charset")
	}
	return nil
}

// validateLink accepts only a Studio in-app path relative to the route root:
// one leading slash, no scheme, backslash, control character, ".." segment
// or leading "//", also when percent-encoded.
func validateLink(link string) error {
	if len(link) > maxLink {
		return invalid("link", "too_long")
	}
	if !strings.HasPrefix(link, "/") || strings.HasPrefix(link, "//") {
		return invalid("link", "link")
	}
	for i := 0; i < len(link); i++ {
		if c := link[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return invalid("link", "link")
		}
	}
	if !utf8.ValidString(link) {
		return invalid("link", "link")
	}
	path := link
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	if decoded, err := url.PathUnescape(path); err != nil || strings.HasPrefix(decoded, "//") {
		return invalid("link", "link")
	}
	for _, segment := range strings.Split(path, "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			return invalid("link", "link")
		}
		for _, part := range strings.Split(decoded, "/") {
			if part == ".." {
				return invalid("link", "link")
			}
		}
		for i := 0; i < len(decoded); i++ {
			if c := decoded[i]; c < 0x20 || c == 0x7f || c == '\\' {
				return invalid("link", "link")
			}
		}
	}
	return nil
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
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
