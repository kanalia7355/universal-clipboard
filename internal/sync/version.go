package sync

import "runtime/debug"

// Version is the Go module version shared by the CLI, daemon and relay.
var Version = func() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "dev"
	}
	return info.Main.Version
}()
