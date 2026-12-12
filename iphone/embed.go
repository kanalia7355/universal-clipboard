// Package iphone bundles the Linux helper with the uclip executable.
package iphone

import _ "embed"

//go:embed bridge.py
var Bridge []byte

//go:embed requirements.txt
var Requirements []byte
