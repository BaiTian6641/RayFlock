// SPDX-License-Identifier: Apache-2.0
package migrations

import _ "embed"

// InitSQL is the frozen Wave-0 SQLite WAL schema DDL.
//
//go:embed 001_init.sql
var InitSQL string
