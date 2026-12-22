// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package raw_query

import (
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"fmt"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

func SafeQuerySummary(query any) string {
	var queryBytes []byte
	var queryType string
	switch value := query.(type) {
	case string:
		queryType = "sql"
		queryBytes = []byte(value)
	default:
		queryType = "structured"
		queryBytes, _ = jsoncodec.Marshal(value, jsonv2.Deterministic(true))
	}
	hash := sha256.Sum256(queryBytes)
	return fmt.Sprintf("query_type=%s query_hash=%s query_length=%d", queryType, hex.EncodeToString(hash[:]), len(queryBytes))
}
