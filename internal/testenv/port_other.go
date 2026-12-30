//go:build !linux

package testenv

import "testing"

// HoldPort is "" here: such a system lets no second socket have the port, whatever both allow.
func HoldPort(testing.TB) string { return "" }
