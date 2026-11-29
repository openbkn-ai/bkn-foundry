// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package drivenadapters

import ()

// Ids reach these endpoints from callers. One written raw with a % or a control
// character made url.Parse fail inside this process, which surfaced as an error
// with no status code instead of the service's answer about the id.
