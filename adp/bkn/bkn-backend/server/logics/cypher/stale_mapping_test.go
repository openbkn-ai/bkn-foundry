// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package cypher

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// staleVega fails every statement with err and answers resource lookups with
// one table resource holding the given fields.
type staleVega struct {
	recordingVega
	fields    []string
	lookupErr error
}

func (v *staleVega) GetResourcesByIDs(context.Context, []string, bool) ([]*interfaces.VegaResource, error) {
	if v.lookupErr != nil {
		return nil, v.lookupErr
	}
	schema := make([]*interfaces.Property, len(v.fields))
	for i, name := range v.fields {
		schema[i] = &interfaces.Property{Name: name, Type: "string"}
	}
	return []*interfaces.VegaResource{
		{ID: "res_order", CatalogID: "cat_1", Category: "table", SchemaDefinition: schema},
	}, nil
}

func staleService(vega *staleVega) *cypherQueryService {
	order := objectType("ot_order", "Order", resource("res_order", "orders"),
		dataProperty("id", "f_id"),
		dataProperty("amount", "f_total"),
	)
	return &cypherQueryService{
		ps:     &stubPermission{},
		schema: &fakeSchemaSource{objectTypes: []*interfaces.ObjectType{order}},
		vba:    vega,
	}
}

func runStale(vega *staleVega, query string) error {
	_, err := staleService(vega).Query(callerContext(), interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: query,
	})
	return err
}

func TestQueryPreservesAViewSourceRejection(t *testing.T) {
	for _, test := range []struct {
		name   string
		reason interfaces.DependencyErrorKind
		status int
	}{
		{"unsupported view", interfaces.DependencyUnsupportedViewSQLSource, http.StatusBadRequest},
		{"views across Catalogs", interfaces.DependencyUnsupportedViewSQLSource, http.StatusNotImplemented},
		{"mismatched source field", interfaces.DependencyViewSourceFieldMismatch, http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			vega := &staleVega{
				recordingVega: recordingVega{err: interfaces.NewDependencyError("vega", "raw_query", test.reason, test.status)},
				fields:        []string{"f_id"},
			}
			err := runStale(vega, "MATCH (o:Order) RETURN o.amount AS amount")
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
				httpErr.ErrorCode != berrors.BknBackend_Cypher_InvalidParameter {
				t.Fatalf("error = %v, want the public view-source rejection", err)
			}
			if got := httpErr.Metadata["reason"]; got != string(test.reason) {
				t.Errorf("reason = %v, want %s", got, test.reason)
			}
			if strings.Contains(err.Error(), "f_total") || strings.Contains(err.Error(), "stale_mappings") {
				t.Errorf("error exposed the mapped column or replaced the view-source rejection: %v", err)
			}
		})
	}
}

// A failure that already has a reason keeps it, whichever reason it is and
// whether it was refused or failed: the reason is what the caller acts on, and
// a stale mapping did not cause it. Only a failure without a reason is
// explained by the mappings, so a reason added later needs no exemption of
// its own.
func TestStaleMappingsLeaveAFailureWithAReasonAsItIs(t *testing.T) {
	vega := &staleVega{fields: []string{"f_id", "F_TOTAL"}}
	service := staleService(vega)
	ctx := callerContext()
	compiled, err := service.compile(ctx, interfaces.CypherQuery{
		KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (o:Order) RETURN o.amount AS amount",
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	failures := map[string]func() *httperrors.HTTPError{
		"refused": func() *httperrors.HTTPError {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_Cypher_InvalidParameter)
		},
		"failed": func() *httperrors.HTTPError {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_Cypher_QueryFailed)
		},
	}
	for name, failure := range failures {
		for _, reason := range []string{
			string(interfaces.DependencyInvalidTemporalFormat),
			string(interfaces.DependencyUnsupportedViewSQLSource),
			string(interfaces.DependencyViewSourceFieldMismatch),
			pagingRejectedReason,
			"a_reason_added_later",
		} {
			given := failure().WithMetadata(map[string]any{"reason": reason})
			if got := service.explainSourceFailure(ctx, compiled, given); got != error(given) {
				t.Errorf("%s with reason %s: err = %v, want it unchanged", name, reason, got)
			}
		}
		// Without a reason the stale mapping is what the caller is told.
		var httpErr *httperrors.HTTPError
		got := service.explainSourceFailure(ctx, compiled, failure())
		if !errors.As(got, &httpErr) || httpErr.Metadata["stale_mappings"] == nil {
			t.Errorf("%s without a reason: err = %v, want the stale mapping named", name, got)
		}
	}
}

// #3515: a property mapped to a field its resource no longer has -- here only its
// case changed after a new scan -- failed as "the compiled query failed, retry
// later", whether vega-backend refused the statement or the data source failed it.
// The property is named now, as text and as data, and nothing of the statement is.
func TestQueryNamesThePropertyWhoseMappedFieldIsGone(t *testing.T) {
	for name, failure := range map[string]error{
		"refused as a bad request": interfaces.NewDependencyError("vega", "raw_query",
			interfaces.DependencyDownstreamError, http.StatusBadRequest),
		"failed at the data source": interfaces.NewDependencyError("vega", "raw_query",
			interfaces.DependencyDownstreamError, http.StatusInternalServerError),
	} {
		t.Run(name, func(t *testing.T) {
			vega := &staleVega{recordingVega: recordingVega{err: failure}, fields: []string{"f_id", "F_TOTAL"}}
			err := runStale(vega, "MATCH (o:Order) RETURN o.id AS id, o.amount AS amount")

			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
				httpErr.ErrorCode != berrors.BknBackend_Cypher_InvalidQuery {
				t.Fatalf("err = %v, want a 400 %s", err, berrors.BknBackend_Cypher_InvalidQuery)
			}
			details, _ := httpErr.ErrorDetails.(string)
			if !strings.Contains(details, "ot_order.amount") || strings.Contains(details, "ot_order.id") {
				t.Errorf("details = %q, want ot_order.amount alone", details)
			}
			if strings.Contains(err.Error(), "f_total") || strings.Contains(err.Error(), "F_TOTAL") ||
				strings.Contains(err.Error(), "orders") {
				t.Errorf("error leaked the statement's columns or table: %v", err)
			}
			want := []StaleMapping{{ObjectTypeID: "ot_order", Property: "amount"}}
			if got := httpErr.Metadata["stale_mappings"]; !reflect.DeepEqual(got, want) {
				t.Errorf("metadata stale_mappings = %#v, want %#v", got, want)
			}
		})
	}
}

// Properties the query does not name are not blamed, even when their mapping is
// stale too: the statement never read them.
func TestQueryBlamesOnlyThePropertiesItNames(t *testing.T) {
	vega := &staleVega{
		recordingVega: recordingVega{err: interfaces.NewDependencyError("vega", "raw_query",
			interfaces.DependencyDownstreamError, http.StatusInternalServerError)},
		fields: []string{"F_ID", "F_TOTAL"},
	}
	err := runStale(vega, "MATCH (o:Order) RETURN o.amount AS amount")
	if details := errorDetailsOf(t, err); !strings.Contains(details, "ot_order.amount") ||
		strings.Contains(details, "ot_order.id") {
		t.Fatalf("details = %q, want ot_order.amount alone", details)
	}
}

// With every mapping intact the failure is reported as before, except that a
// statement the data source refused as a bad request is no longer a 500 that
// invites a retry.
func TestQueryKeepsItsFailureWhenTheMappingsHold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{
			name: "refused as a bad request",
			err: interfaces.NewDependencyError("vega", "raw_query",
				interfaces.DependencyDownstreamError, http.StatusBadRequest),
			status: http.StatusBadRequest,
			code:   berrors.BknBackend_Cypher_InvalidParameter,
		},
		{
			name: "failed at the data source",
			err: interfaces.NewDependencyError("vega", "raw_query",
				interfaces.DependencyDownstreamError, http.StatusInternalServerError),
			status: http.StatusInternalServerError,
			code:   berrors.BknBackend_Cypher_QueryFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vega := &staleVega{recordingVega: recordingVega{err: tc.err}, fields: []string{"f_id", "f_total"}}
			err := runStale(vega, "MATCH (o:Order) RETURN o.amount AS amount")
			if got := statusOf(t, err); got != tc.status {
				t.Fatalf("status = %d, want %d", got, tc.status)
			}
			if got := errorCodeOf(t, err); got != tc.code {
				t.Fatalf("code = %s, want %s", got, tc.code)
			}
		})
	}
}

// With every mapping intact, a statement the data source refused is blamed on a
// missing column only when the source said so. Oracle refusing a date compared
// as a string was told its column was gone and to map it again (openbkn-ee#1702).
func TestQueryRefusalSaysWhetherAColumnIsMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    interfaces.DependencyErrorKind
		want    string
		notWant string
	}{
		{name: "a value the source will not take", kind: interfaces.DependencyDownstreamError,
			want: "取值与列的类型不符", notWant: "重新扫描"},
		{name: "a column the source does not have", kind: interfaces.DependencyUnknownColumn,
			want: "重新扫描数据资源", notWant: "取值与列的类型不符"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vega := &staleVega{
				recordingVega: recordingVega{err: interfaces.NewDependencyError("vega", "raw_query", tc.kind, http.StatusBadRequest)},
				fields:        []string{"f_id", "f_total"},
			}
			err := runStale(vega, "MATCH (o:Order) WHERE o.amount > '2025-01-01' RETURN o.id AS id")
			if got := errorCodeOf(t, err); got != berrors.BknBackend_Cypher_InvalidParameter {
				t.Fatalf("code = %s, want %s", got, berrors.BknBackend_Cypher_InvalidParameter)
			}
			details := errorDetailsOf(t, err)
			if !strings.Contains(details, tc.want) || strings.Contains(details, tc.notWant) {
				t.Errorf("details = %q, want %q and not %q", details, tc.want, tc.notWant)
			}
		})
	}
}

func TestQueryReportsTemporalFailure(t *testing.T) {
	for _, tc := range []struct {
		language i18n.Language
		detail   string
	}{
		{i18n.SimplifiedChinese, "小数秒最多 9 位。"},
		{i18n.AmericanEnglish, "Fractional seconds may have up to 9 digits."},
	} {
		t.Run(string(tc.language), func(t *testing.T) {
			vega := &staleVega{
				recordingVega: recordingVega{err: interfaces.NewDependencyError("vega", "raw_query", interfaces.DependencyInvalidTemporalFormat, http.StatusBadRequest)},
				fields:        []string{"f_id", "F_TOTAL"},
			}
			ctx := i18n.WithLanguage(callerContext(), tc.language)
			_, err := staleService(vega).Query(ctx, interfaces.CypherQuery{
				KNID: "kn_1", Branch: interfaces.MAIN_BRANCH, Query: "MATCH (o:Order) WHERE o.amount > '2025-01-01' RETURN o.id AS id",
			})
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
				httpErr.ErrorCode != berrors.BknBackend_Cypher_InvalidParameter {
				t.Fatalf("err = %v, want a 400 %s", err, berrors.BknBackend_Cypher_InvalidParameter)
			}
			if detail := errorDetailsOf(t, err); !strings.Contains(detail, "YYYY-MM-DDTHH:mm:ss[.fraction]") ||
				!strings.Contains(detail, tc.detail) || strings.Contains(detail, "F_TOTAL") {
				t.Errorf("details = %q, want the format and %q without a physical column", detail, tc.detail)
			}
			wantMetadata := map[string]any{"reason": "invalid_temporal_format"}
			if !reflect.DeepEqual(httpErr.Metadata, wantMetadata) {
				t.Errorf("metadata = %#v, want %#v", httpErr.Metadata, wantMetadata)
			}
		})
	}
}

// A refusal and a timeout keep their own answers: the mapping check only explains
// a failure the data source gave no reason for. A failure whose schemas cannot be
// read, or that come without fields, is reported as it is.
func TestQueryDoesNotBlameMappingsItCannotCheck(t *testing.T) {
	stale := []string{"f_id", "F_TOTAL"}
	failed := interfaces.NewDependencyError("vega", "raw_query",
		interfaces.DependencyDownstreamError, http.StatusInternalServerError)
	for _, tc := range []struct {
		name string
		vega *staleVega
		code string
	}{
		{
			name: "refused resource",
			vega: &staleVega{recordingVega: recordingVega{err: interfaces.NewDependencyError("vega", "raw_query",
				interfaces.DependencyForbidden, http.StatusForbidden)}, fields: stale},
			code: berrors.BknBackend_Cypher_Forbidden,
		},
		{
			name: "timed out",
			vega: &staleVega{recordingVega: recordingVega{err: interfaces.NewDependencyError("vega", "raw_query",
				interfaces.DependencyTimeout, http.StatusInternalServerError)}, fields: stale},
			code: berrors.BknBackend_Cypher_QueryTimeout,
		},
		{
			name: "schemas unavailable",
			vega: &staleVega{recordingVega: recordingVega{err: failed}, lookupErr: errors.New("vega-backend unavailable")},
			code: berrors.BknBackend_Cypher_QueryFailed,
		},
		{
			name: "resource without fields",
			vega: &staleVega{recordingVega: recordingVega{err: failed}},
			code: berrors.BknBackend_Cypher_QueryFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runStale(tc.vega, "MATCH (o:Order) RETURN o.amount AS amount")
			if got := errorCodeOf(t, err); got != tc.code {
				t.Fatalf("code = %s, want %s", got, tc.code)
			}
		})
	}
}
