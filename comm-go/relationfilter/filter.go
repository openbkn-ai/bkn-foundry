// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package relationfilter defines the typed, same-catalog relation membership
// contract shared by authorization and data query services.
package relationfilter

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	Operation = "relation_in"
	MaxStages = 3
	MaxValues = 1000
)

type Filter struct {
	TargetResourceID string   `json:"target_resource_id"`
	Stages           []Stage  `json:"stages"`
	InputType        string   `json:"input_type"`
	Values           []string `json:"values"`
}

type Stage struct {
	ObjectTypeID string `json:"object_type_id,omitempty"`
	ResourceID   string `json:"resource_id"`
	FilterField  string `json:"filter_field"`
	OutputField  string `json:"output_field"`
}

// Normalize validates the wire-level contract and canonicalizes the identity
// set. Resource/schema authorization is performed by the execution service.
var resourceIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func Normalize(filter Filter) (Filter, error) {
	if !resourceIDPattern.MatchString(filter.TargetResourceID) || len(filter.Stages) < 1 || len(filter.Stages) > MaxStages ||
		len(filter.Values) < 1 || len(filter.Values) > MaxValues ||
		(filter.InputType != "string" && filter.InputType != "integer") {
		return Filter{}, errors.New("invalid relation membership definition")
	}
	for _, stage := range filter.Stages {
		if !resourceIDPattern.MatchString(stage.ResourceID) || strings.TrimSpace(stage.FilterField) == "" || strings.TrimSpace(stage.OutputField) == "" {
			return Filter{}, errors.New("invalid relation membership stage")
		}
	}
	for _, value := range filter.Values {
		if value == "" {
			return Filter{}, errors.New("empty relation membership identity")
		}
		if filter.InputType == "integer" {
			number, err := strconv.ParseInt(value, 10, 64)
			if err != nil || strconv.FormatInt(number, 10) != value {
				return Filter{}, errors.New("invalid integer relation membership identity")
			}
		}
	}
	filter.Stages = slices.Clone(filter.Stages)
	filter.Values = slices.Clone(filter.Values)
	slices.Sort(filter.Values)
	filter.Values = slices.Compact(filter.Values)
	return filter, nil
}
