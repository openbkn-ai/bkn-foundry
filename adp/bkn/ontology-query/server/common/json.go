// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package common

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"

	"github.com/gin-gonic/gin/binding"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// BindJSON decodes an HTTP request body and applies Gin's validator.
func BindJSON(reader io.Reader, target any) error {
	if err := jsoncodec.UnmarshalDecode(jsontext.NewDecoder(reader), target); err != nil {
		return err
	}
	return binding.Validator.ValidateStruct(target)
}

// Consume number tokens directly so legacy merge behavior cannot replace a
// preseeded json.Number with a float64 while decoding into an interface.
var strictJSONNumbers = jsonv2.WithUnmarshalers(jsonv2.UnmarshalFromFunc(
	func(decoder *jsontext.Decoder, target *any) error {
		if decoder.PeekKind() != '0' {
			return errors.ErrUnsupported
		}
		token, err := decoder.ReadToken()
		if err != nil {
			return err
		}
		*target = json.Number(token.String())
		return nil
	},
))

// BindStrictJSON preserves number literals, rejects duplicate and unknown
// fields, and applies Gin validation. It is used by first-version contracts that do not
// carry backward-compatible request fields.
func BindStrictJSON(reader io.Reader, target any) error {
	decoder := jsontext.NewDecoder(reader, jsontext.AllowInvalidUTF8(true))
	if err := jsoncodec.UnmarshalDecode(decoder, target, json.DefaultOptionsV1(),
		jsontext.AllowDuplicateNames(false), jsonv2.RejectUnknownMembers(true),
		json.ReportErrorsWithLegacySemantics(false), strictJSONNumbers); err != nil {
		return err
	}
	if _, err := decoder.ReadValue(); err != io.EOF {
		if err == nil {
			return errors.New("request body must contain a single JSON value")
		}
		return err
	}
	return binding.Validator.ValidateStruct(target)
}
