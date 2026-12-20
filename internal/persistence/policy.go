package persistence

import "fmt"

// FsyncPolicy says how often the log file is forced onto the physical disk
// (fsync). It trades speed against how much a power failure can cost you.
type FsyncPolicy uint8

// The zero value is deliberately NOT a valid policy, so forgetting to choose one
// is an error instead of a silent default (same trick as store.Kind).
const (
	// FsyncEverySec syncs once per second from a background goroutine. A power
	// cut loses at most about one second of writes. This is the Redis default
	// and the usual best trade-off.
	FsyncEverySec FsyncPolicy = iota + 1

	// FsyncAlways syncs after EVERY command, before the command is answered
	// from the log's point of view. Nothing acknowledged is ever lost, but each
	// write now costs a disk flush (often 1-10 ms), so throughput drops a lot.
	FsyncAlways

	// FsyncNo never syncs by itself; the operating system decides when to flush
	// (typically within 30 seconds). Fastest, least safe against power loss.
	// Data still survives a crash of the server process.
	FsyncNo
)

// String returns the name used on the command line.
func (p FsyncPolicy) String() string {
	switch p {
	case FsyncEverySec:
		return "everysec"
	case FsyncAlways:
		return "always"
	case FsyncNo:
		return "no"
	}
	return fmt.Sprintf("FsyncPolicy(%d)", uint8(p))
}

// ParseFsyncPolicy converts a command line value ("always", "everysec", "no")
// into a policy.
func ParseFsyncPolicy(s string) (FsyncPolicy, error) {
	switch s {
	case "everysec":
		return FsyncEverySec, nil
	case "always":
		return FsyncAlways, nil
	case "no":
		return FsyncNo, nil
	}
	return 0, fmt.Errorf("persistence: unknown fsync policy %q (want always, everysec or no)", s)
}
