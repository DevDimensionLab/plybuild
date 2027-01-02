//go:build !darwin || !cgo

package main

import "errors"

func drained(string) error {
	return errors.New("checking loaded executable identities requires macOS and a build with cgo")
}
