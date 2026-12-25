package lab_test

import (
	"testing"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// TestKeep starts a system and leaves it running, to try things by hand:
//
//	go test ./lab -run Keep -keep -db bun/sqlserver -replicas 2 -timeout 0 -v
func TestKeep(t *testing.T) { lab.Keep(t) }
