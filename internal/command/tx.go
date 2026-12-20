package command

import (
	"red/internal/resp"
)

// Transactions: MULTI, EXEC, DISCARD.
//
//	MULTI                start collecting commands
//	SET a 1              -> +QUEUED     (not executed yet)
//	INCR a               -> +QUEUED
//	EXEC                 run them all, return one array with every reply
//	DISCARD              throw the queue away instead
//
// The guarantee is ISOLATION: between the first and the last queued command, no
// other client's command runs (Registry.execMu). It is NOT rollback: if the
// second command fails at run time (say INCR on a non-number), the first one
// stays done and EXEC just reports the error in that slot. Real Redis behaves
// the same way, which is why it can keep transactions so cheap.
//
// A command that cannot even be queued (unknown name, wrong argument count)
// poisons the transaction: EXEC answers EXECABORT and runs nothing.
//
// Not implemented: WATCH / UNWATCH (optimistic locking).

func registerTxCommands(r *Registry) {
	r.Register(Command{Name: "multi", Arity: 1, Flags: FlagTx, Fn: cmdMulti})
	r.Register(Command{Name: "exec", Arity: 1, Flags: FlagTx, Fn: cmdExec})
	r.Register(Command{Name: "discard", Arity: 1, Flags: FlagTx, Fn: cmdDiscard})
}

// MULTI -> OK. From now on the registry queues this client's commands.
func cmdMulti(c *Context, args [][]byte) resp.Value {
	s := c.Session
	if s == nil {
		return needSession
	}
	if s.InMulti {
		return resp.Error("ERR MULTI calls can not be nested")
	}
	s.InMulti = true
	return replyOK
}

// DISCARD -> OK. Forget the queued commands and leave transaction mode.
func cmdDiscard(c *Context, args [][]byte) resp.Value {
	s := c.Session
	if s == nil || !s.InMulti {
		return resp.Error("ERR DISCARD without MULTI")
	}
	s.InMulti, s.TxQueue, s.TxAborted = false, nil, false
	return replyOK
}

// EXEC -> an array with the reply of every queued command, in order.
//
// Steps:
//  1. leave transaction mode (whatever happens next);
//  2. refuse if the transaction was poisoned;
//  3. take execMu for WRITING: wait for commands already running, and keep new
//     ones out until we finish. That is what makes the block atomic;
//  4. run each queued command with Registry.run (which would deadlock on
//     execMu if it tried to take it again, so it does not);
//  5. write the write commands to the log as ONE block
//     MULTI, cmd, cmd, ..., EXEC. On restart the block is replayed as a unit; a
//     crash in the middle of the block leaves an unfinished MULTI at the end of
//     the file, which replay simply never executes. All or nothing, even across
//     a crash.
func cmdExec(c *Context, args [][]byte) resp.Value {
	s := c.Session
	if s == nil || !s.InMulti {
		return resp.Error("ERR EXEC without MULTI")
	}
	queue, aborted := s.TxQueue, s.TxAborted
	s.InMulti, s.TxQueue, s.TxAborted = false, nil, false
	if aborted {
		return resp.Error("EXECABORT Transaction discarded because of previous errors.")
	}

	r := c.Registry
	r.execMu.Lock()
	defer r.execMu.Unlock()
	now := c.now // one instant for the whole transaction

	// If the log is already broken, refuse the whole transaction before any of
	// it runs (rather than half-applying it with every write refused).
	if err := r.persistenceError(); err != nil && queueHasWrite(r, queue) {
		return writesDisabledReply(err)
	}

	replies := make([]resp.Value, len(queue))
	var logged [][][]byte
	collect := &logged
	if r.onWrite == nil {
		collect = nil // nothing is being logged, so nothing to collect
	}
	for i, q := range queue {
		cmd, _ := r.resolve(q) // it passed this check when it was queued
		replies[i] = r.run(cmd, q, s, now, collect)
	}

	if len(logged) > 0 {
		block := make([][][]byte, 0, len(logged)+2)
		block = append(block, [][]byte{[]byte("MULTI")})
		block = append(block, logged...)
		block = append(block, [][]byte{[]byte("EXEC")})
		for _, entry := range block {
			if err := r.onWrite(now, entry); err != nil {
				// The transaction already ran in memory; the log has none (or
				// only an unfinished MULTI, which replay ignores). Report the
				// failure instead of the replies.
				return persistFailedReply(err)
			}
		}
	}
	return resp.Array(replies...)
}

// queueHasWrite reports whether any queued command is a write.
func queueHasWrite(r *Registry, queue [][][]byte) bool {
	for _, q := range queue {
		if cmd, _ := r.resolve(q); cmd != nil && cmd.Flags&FlagWrite != 0 {
			return true
		}
	}
	return false
}
