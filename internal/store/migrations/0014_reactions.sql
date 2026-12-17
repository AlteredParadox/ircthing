-- 0014_reactions: message reactions (+draft/react / +draft/unreact client
-- tags, https://ircv3.net/specs/client-tags/react).
--
-- A reaction is not a message: it arrives as a TAGMSG (or rides on a
-- PRIVMSG) naming its parent by msgid, and can be withdrawn again. So it
-- is state attached to a message rather than a row of scrollback — one row
-- per (buffer, parent msgid, sender, reaction), deleted by an unreact.
--
-- The parent is referenced by msgid, not by messages.id: the same message
-- can be stored more than once over its life (pruned, then fetched again
-- from server-side history) and its reactions must find it either way.
-- Deleting the buffer cascades; reactions whose parent was pruned are
-- swept by the retention pass (see pruneOrphanReactions).

CREATE TABLE reactions (
    buffer_id INTEGER NOT NULL REFERENCES buffers(id) ON DELETE CASCADE,
    msgid     TEXT NOT NULL,    -- the parent message's msgid
    sender    TEXT NOT NULL,    -- reacting nick, as sent
    reaction  TEXT NOT NULL,    -- the tag value: an emoji or short text
    ts        INTEGER NOT NULL, -- unix ms it was (first) seen
    PRIMARY KEY (buffer_id, msgid, sender, reaction)
) STRICT, WITHOUT ROWID;
