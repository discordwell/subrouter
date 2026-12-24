//go:build !darwin && !linux

package main

import "errors"

func parentArgs() ([]string, error) { return nil, errors.New("not known on this system") }
