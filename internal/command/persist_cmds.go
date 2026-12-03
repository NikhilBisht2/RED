package command

import "red/internal/resp"

// registerPersistenceCommands registers the commands that control the
// append-only file. Persistence itself lives in package persistence; the
// registry only receives a function to call (WithRewrite).
func registerPersistenceCommands(r *Registry) {
	r.Register(Command{Name: "bgrewriteaof", Arity: 1, Flags: FlagExclusive, Fn: cmdBGRewriteAOF})
}

// BGREWRITEAOF compacts the append-only file: it replaces the long history of
// commands with the shortest log that rebuilds the current data.
//
// Real Redis does this in a forked child process, hence "BG" (background). We
// do it SYNCHRONOUSLY while holding the write lock, so writes pause for the
// duration (reads do not) and the rewrite is finished when the reply arrives.
// The reply says so instead of claiming a background job was started.
//
// This is also the recovery path after an append-only file failure: a
// successful rewrite builds a fresh file from memory and re-enables writes.
func cmdBGRewriteAOF(c *Context, args [][]byte) resp.Value {
	if c.Registry.rewrite == nil {
		return resp.Error("ERR the append-only file is not enabled (start the server with -aof)")
	}
	if err := c.Registry.rewrite(); err != nil {
		return resp.Error("ERR append-only file rewrite failed: " + err.Error())
	}
	return resp.SimpleString("Append only file rewrite completed (synchronous, not in the background)")
}
