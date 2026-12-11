// Copyright (c) 2026 OpenBKN
// SPDX-License-Identifier: LicenseRef-OpenBKN
// Licensed under the OpenBKN License, a modified Apache 2.0 with Additional
// Conditions. See LICENSE-OPENBKN.txt in the repository root for the full text.

package entity

import "errors"

// ErrUnauthenticated means the bearer token is missing or not active.
var ErrUnauthenticated = errors.New("token is missing or not active")
