// Package persistence makes the in-memory database survive a restart, using an
// APPEND-ONLY FILE (AOF).
//
// # The idea
//
// Every write command that succeeds is appended to a file, encoded as a RESP
// array exactly as a client would have sent it. To restore the database after a
// restart, read the file from the start and run every command again against an
// empty store. The store ends up in precisely the state it had before.
//
// Using RESP as the log format is deliberate: the parser that reads client
// commands also reads the log, and the file can be inspected with any text
// viewer or fed to real Redis tools.
//
// # Files in this package
//
//	doc.go      this overview
//	policy.go   FsyncPolicy: how often the file is forced to disk
//	aof.go      AOF: Open, Append, Sync, Close  (the writing side)
//	replay.go   Replay: reading the log back, and repairing a damaged tail
//	rewrite.go  Snapshot and AOF.Rewrite: compacting the log
//
// # How it plugs into the rest of the server
//
//	command.Registry --(write hook)--> AOF.Append      while running
//	AOF file ---------> Replay --(callback)--> Registry   at startup
//	store.Range ------> Snapshot --> AOF.Rewrite          on BGREWRITEAOF
//
// The package knows nothing about what a command means. It moves lists of byte
// strings. (Only rewrite.go knows how to describe a stored value as commands.)
//
// # Time
//
// Commands can behave differently depending on whether a key has expired yet,
// so the log is replayed on the timeline it was written on: a small AOFTIME
// marker entry records the clock whenever it changes, and the engine moves a
// replay clock to it (see package engine). Relative expiry options are also
// rewritten as absolute deadlines before logging (see command.loggableArgs).
//
// # Durability: two different failure modes
//
// Writing to a file is a two step affair, and the steps protect against
// different disasters:
//
//  1. write(): the bytes reach the operating system's cache. They survive the
//     death of THIS PROCESS (kill -9, a panic), because the OS still owns them.
//     Append does this for every command, with every policy.
//
//  2. fsync(): the OS forces its cache onto the physical disk. Only this
//     survives a power cut or a kernel crash. It is slow (milliseconds), so how
//     often it runs is configurable: see FsyncPolicy.
package persistence
