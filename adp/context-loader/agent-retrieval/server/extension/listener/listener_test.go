// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package listener

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/licverify"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

func nop(interfaces.Logger) http.Handler { return http.NotFoundHandler() }

func TestRegisterAndList(t *testing.T) {
	ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(func() { ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	if len(Registered()) != 0 {
		t.Fatal("a fresh socket must be empty")
	}
	Register(Spec{Capability: "probe", MinEdition: licverify.EditionProfessional, Name: "zeta", Handler: nop})
	Register(Spec{Capability: "probe", MinEdition: licverify.EditionProfessional, Name: "alpha", Handler: nop})
	got := Registered()
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "zeta" {
		t.Fatalf("listeners: %+v", got)
	}
}

func TestRegisterRejectsBadSpecs(t *testing.T) {
	for name, s := range map[string]Spec{
		"no name":    {Capability: "p", MinEdition: licverify.EditionProfessional, Handler: nop},
		"upper case": {Capability: "p", MinEdition: licverify.EditionProfessional, Name: "Sandbox", Handler: nop},
		"too long":   {Capability: "p", MinEdition: licverify.EditionProfessional, Name: "abcdefghijkl", Handler: nop},
		"no handler": {Capability: "p", MinEdition: licverify.EditionProfessional, Name: "ok"},
		"underscore": {Capability: "p", MinEdition: licverify.EditionProfessional, Name: "a_b", Handler: nop},
	} {
		func() {
			ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: Register did not panic", name)
				}
			}()
			Register(s)
		}()
	}
}

// A listener the licence does not cover answers exactly like a gin router that
// has no such route: same status, headers (but Date) and body over a real
// connection.
func TestUnlicensedListenerAnswersLikeAnUnservedRoute(t *testing.T) {
	ResetForTest(entitlement.FixedGate(licverify.EditionCommunity))
	t.Cleanup(func() { ResetForTest(entitlement.FixedGate(licverify.EditionCommunity)) })
	served := false
	spec := Spec{Capability: "probe", MinEdition: licverify.EditionProfessional, Name: "probe",
		Handler: func(interfaces.Logger) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { served = true })
		}}

	gin.SetMode(gin.TestMode)
	reference := httptest.NewServer(gin.New())
	defer reference.Close()
	unlicensed := httptest.NewServer(spec.Serve(nil))
	defer unlicensed.Close()

	get := func(srv *httptest.Server, method string) (int, http.Header, string) {
		req, err := http.NewRequest(method, srv.URL+"/anything", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		header := resp.Header.Clone()
		header.Del("Date")
		return resp.StatusCode, header, string(body)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		wantStatus, wantHeader, wantBody := get(reference, method)
		status, header, body := get(unlicensed, method)
		if status != wantStatus || body != wantBody || !reflect.DeepEqual(header, wantHeader) {
			t.Errorf("%s: got %d %v %q, want %d %v %q", method, status, header, body, wantStatus, wantHeader, wantBody)
		}
	}
	if served {
		t.Fatal("the handler ran under a licence that does not cover it")
	}
}
