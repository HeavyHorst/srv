//go:build !srv_qemu_lifecycle || !linux

package vmrunner

import "io"

// Production builds have no timing, read counter or verification pass.
type backupProbe struct{}

func (*backupProbe) registryLocked() func()           { return func() {} }
func (*backupProbe) startDelta() func()               { return func() {} }
func (*backupProbe) reader(r io.ReaderAt) io.ReaderAt { return r }
func (*backupProbe) checkSnapshot(*backupDisk) error  { return nil }
