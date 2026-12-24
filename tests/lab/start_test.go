package lab_test

import (
	"testing"

	"github.com/go-behemoth/behemoth/tests/lab"
)

// A replica starts and stops cleanly on the chosen components.
func TestStart(t *testing.T) { lab.Run(t, func(*lab.Lab) {}) }
