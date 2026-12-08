package seed

import _ "embed"

// DefaultSQL seeds one outlet and two unpaid bills of Rp60.000 each.
//
//go:embed seed.sql
var DefaultSQL string

