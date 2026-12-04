// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package cypher

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckStatementReturnsTheParametersItUses(t *testing.T) {
	names, err := CheckStatement("MATCH (o:order {order_id: $order_id, line_no: $line_no})-[:ships]->(s:shipment) " +
		"WHERE s.status = $status OR s.carrier = $status RETURN count(s)")
	require.NoError(t, err)
	assert.Equal(t, []string{"line_no", "order_id", "status"}, names)
}

// A parameter whose name is not a plain identifier is written backticked, as Studio's default
// statement does for a primary key like order-no. The statement binds it by the raw name, so the
// name returned for the parameter table must be the raw one too.
func TestCheckStatementReturnsBacktickedParametersByTheirRawName(t *testing.T) {
	names, err := CheckStatement("MATCH (o:order {`order-no`: $`order-no`}) WHERE o.region = $`2nd region` " +
		"AND o.status = $status RETURN count(o)")
	require.NoError(t, err)
	assert.Equal(t, []string{"2nd region", "order-no", "status"}, names)
}

func TestCheckStatementIgnoresDollarInsideStrings(t *testing.T) {
	names, err := CheckStatement("MATCH (o:order {order_id: $id}) WHERE o.note = 'costs $5' RETURN count(o)")
	require.NoError(t, err)
	assert.Equal(t, []string{"id"}, names)
}

func TestCheckStatementRefusesWritesAndSyntaxErrors(t *testing.T) {
	_, err := CheckStatement("MATCH (o:order) DELETE o")
	require.Error(t, err)
	var unsupported *Unsupported
	assert.True(t, errors.As(err, &unsupported), "a write is outside the subset: %v", err)

	_, err = CheckStatement("MATCH (o:order RETURN o")
	var syntax SyntaxErrors
	assert.True(t, errors.As(err, &syntax), "syntax error expected: %v", err)
}
