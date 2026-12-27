package main

import (
	"bytes"
	"os"
)

// sameBytes reports whether two files hold the same bytes; a file that cannot be read holds none
// anybody can vouch for, so the answer is no. It is how install tells this build from another:
// by the bytes and not by the version, because two builds between releases carry the same one.
func sameBytes(a, b string) bool {
	x, err := os.ReadFile(a)
	if err != nil {
		return false
	}
	y, err := os.ReadFile(b)
	return err == nil && bytes.Equal(x, y)
}
