// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"bytes"
	"sort"
	"sync"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// ExtraConcepts are the concept lists an extension contributes to a retrieval
// answer, keyed by the response key they are written under (see
// extension/conceptkind). It is empty in a build with no extension registered,
// and the answers then marshal exactly as they always did.
type ExtraConcepts map[string][]any

var (
	leadMu   sync.RWMutex
	leadKeys = map[string]bool{}
)

// LeadExtraKey writes the extension key's list before the core's fields in
// every answer that carries it, in JSON and in TOON. It is for short guidance
// the Agent should read first, and that a client showing only the start of a
// long answer must still see. Assembly time only; see conceptkind.Kind.Lead.
func LeadExtraKey(key string) {
	leadMu.Lock()
	defer leadMu.Unlock()
	leadKeys[key] = true
}

// ResetLeadExtraKeysForTest forgets every leading key. Panics outside a test binary.
func ResetLeadExtraKeysForTest() {
	if !testing.Testing() {
		panic("interfaces: ResetLeadExtraKeysForTest is test-only")
	}
	leadMu.Lock()
	defer leadMu.Unlock()
	leadKeys = map[string]bool{}
}

func isLeadKey(key string) bool {
	leadMu.RLock()
	defer leadMu.RUnlock()
	return leadKeys[key]
}

// writtenKeys are the extra keys an answer writes, leading ones first, each
// group in key order. keepEmpty decides whether a key whose list is empty is
// written (search_schema always writes the keys of the kinds it serves) or
// omitted (kn_search).
func (extra ExtraConcepts) writtenKeys(keepEmpty bool) (lead, rest []string) {
	for key, items := range extra {
		if !keepEmpty && len(items) == 0 {
			continue
		}
		if isLeadKey(key) {
			lead = append(lead, key)
		} else {
			rest = append(rest, key)
		}
	}
	sort.Strings(lead)
	sort.Strings(rest)
	return lead, rest
}

// marshalWithExtra writes the leading extra keys, then base, then the other
// extra keys.
func marshalWithExtra(base any, extra ExtraConcepts, keepEmpty bool) ([]byte, error) {
	raw, err := jsoncodec.Marshal(base)
	if err != nil || len(extra) == 0 {
		return raw, err
	}
	lead, rest := extra.writtenKeys(keepEmpty)
	if len(lead) == 0 && len(rest) == 0 {
		return raw, nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '{' || raw[len(raw)-1] != '}' {
		return raw, nil
	}
	var out bytes.Buffer
	out.WriteByte('{')
	needComma := false
	write := func(keys []string) error {
		for _, key := range keys {
			items := extra[key]
			if items == nil {
				items = []any{}
			}
			name, err := jsoncodec.Marshal(key)
			if err != nil {
				return err
			}
			value, err := jsoncodec.Marshal(items)
			if err != nil {
				return err
			}
			if needComma {
				out.WriteByte(',')
			}
			needComma = true
			out.Write(name)
			out.WriteByte(':')
			out.Write(value)
		}
		return nil
	}
	if err := write(lead); err != nil {
		return nil, err
	}
	if body := bytes.TrimSpace(raw[1 : len(raw)-1]); len(body) > 0 {
		if needComma {
			out.WriteByte(',')
		}
		needComma = true
		out.Write(body)
	}
	if err := write(rest); err != nil {
		return nil, err
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// MarshalJSON writes the extension's concept lists around the core's fields:
// the leading ones before, the others after.
func (r SearchSchemaResp) MarshalJSON() ([]byte, error) {
	type plain SearchSchemaResp
	return marshalWithExtra(plain(r), r.Extra, true)
}

// TOONLeadKeys are the keys TOON writes before the others, in order.
func (r SearchSchemaResp) TOONLeadKeys() []string {
	lead, _ := r.Extra.writtenKeys(true)
	return lead
}

// MarshalJSON writes the extension's non-empty concept lists around the core's
// fields: the leading ones before, the others after.
func (r KnSearchResp) MarshalJSON() ([]byte, error) {
	type plain KnSearchResp
	return marshalWithExtra(plain(r), r.Extra, false)
}

// TOONLeadKeys are the keys TOON writes before the others, in order.
func (r KnSearchResp) TOONLeadKeys() []string {
	lead, _ := r.Extra.writtenKeys(false)
	return lead
}
