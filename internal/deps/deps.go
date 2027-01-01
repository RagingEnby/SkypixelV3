// Package deps pins golang.org/x/sync, the one module in go.mod that no
// package imports yet, so go mod tidy keeps it. Delete this package and run
// go mod tidy once something imports golang.org/x/sync or the module is no
// longer wanted.
package deps

import (
	_ "golang.org/x/sync/singleflight"
)
