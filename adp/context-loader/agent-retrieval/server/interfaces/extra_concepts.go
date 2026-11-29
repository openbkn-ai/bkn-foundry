// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"bytes"
	"sort"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// ExtraConcepts are the concept lists an extension contributes to a retrieval
// answer, keyed by the response key they are written under (see
// extension/conceptkind). It is empty in a build with no extension registered,
// and the answers then marshal exactly as they always did.
type ExtraConcepts map[string][]any

// marshalWithExtra writes base followed by the extra keys. keepEmpty decides
// whether a key whose list is empty is written (search_schema always writes
// the keys of the kinds it serves) or omitted (kn_search).
func marshalWithExtra(base any, extra ExtraConcepts, keepEmpty bool) ([]byte, error) {
	raw, err := jsoncodec.Marshal(base)
	if err != nil || len(extra) == 0 {
		return raw, err
	}
	keys := make([]string, 0, len(extra))
	for key, items := range extra {
		if keepEmpty || len(items) > 0 {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return raw, nil
	}
	sort.Strings(keys)
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[len(raw)-1] != '}' {
		return raw, nil
	}
	var out bytes.Buffer
	out.Write(raw[:len(raw)-1])
	needComma := len(bytes.TrimSpace(raw[1:len(raw)-1])) > 0
	for _, key := range keys {
		items := extra[key]
		if items == nil {
			items = []any{}
		}
		name, err := jsoncodec.Marshal(key)
		if err != nil {
			return nil, err
		}
		value, err := jsoncodec.Marshal(items)
		if err != nil {
			return nil, err
		}
		if needComma {
			out.WriteByte(',')
		}
		needComma = true
		out.Write(name)
		out.WriteByte(':')
		out.Write(value)
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// MarshalJSON writes the extension's concept lists after the core's fields.
func (r SearchSchemaResp) MarshalJSON() ([]byte, error) {
	type plain SearchSchemaResp
	return marshalWithExtra(plain(r), r.Extra, true)
}

// MarshalJSON writes the extension's non-empty concept lists after the core's fields.
func (r KnSearchResp) MarshalJSON() ([]byte, error) {
	type plain KnSearchResp
	return marshalWithExtra(plain(r), r.Extra, false)
}
