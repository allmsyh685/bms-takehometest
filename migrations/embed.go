package migrations

import _ "embed"

// InitSQL contains the relational schema DDL for the payment adapter database.
//
//go:embed 001_init.sql
var InitSQL string

