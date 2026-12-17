-- 0014_reactions: message reactions (+draft/react / +draft/unreact client
-- tags, https://ircv3.net/specs/client-tags/react).
--
-- A reaction is not a message: it arrives as a TAGMSG (or rides on a
-- PRIVMSG) naming its parent by msgid, and can be withdrawn again. So it
-- is state attached to a message rather than a row of scrollback — one row
-- per (buffer, parent msgid, sender, reaction).
--
-- A withdrawal does not delete the row: it marks it removed and stamps it
-- with the withdrawal's time. The same events reach us again out of order
-- — history replayed after a reconnect, or an older page fetched on
-- request — and only the row's own timestamp can tell an older "react"
-- from a newer "unreact". The newest event wins; a deleted row would have
-- nothing to compare against and the reaction would come back.
--
-- The parent is referenced by msgid, not by messages.id: the same message
-- can be stored more than once over its life (pruned, then fetched again
-- from server-side history) and its reactions must find it either way.
-- Deleting the buffer cascades; reactions whose parent was pruned are
-- swept by the retention pass (see pruneOrphanReactions).

CREATE TABLE reactions (
    buffer_id INTEGER NOT NULL REFERENCES buffers(id) ON DELETE CASCADE,
    msgid     TEXT NOT NULL,    -- the parent message's msgid
    sender    TEXT NOT NULL,    -- who reacted: the nick FOLDED by the network's casemapping (identity)
    nick      TEXT NOT NULL DEFAULT '', -- the same nick as last spelled, for display ('' = show sender)
    reaction  TEXT NOT NULL,    -- the tag value: an emoji or short text
    ts        INTEGER NOT NULL, -- unix ms of the newest react/unreact applied
    removed   INTEGER NOT NULL DEFAULT 0, -- 1: withdrawn (a tombstone, never shown)
    PRIMARY KEY (buffer_id, msgid, sender, reaction)
) STRICT, WITHOUT ROWID;
