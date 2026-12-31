// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package datapolicy

import "testing"

func ResetForTest() {
	if !testing.Testing() {
		panic("datapolicy: ResetForTest is test-only")
	}
	implementation.Store(nil)
	managementFactory = nil
}
