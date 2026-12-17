// ircthing — a self-hosted, always-connected web IRC client.
// Copyright (C) 2026 AlteredParadox
//
// This program is free software: you can redistribute it and/or modify it
// under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.
//
// This program is distributed in the hope that it will be useful, but WITHOUT
// ANY WARRANTY; without even the implied warranty of MERCHANTABILITY or
// FITNESS FOR A PARTICULAR PURPOSE. See the GNU Affero General Public License
// for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <https://www.gnu.org/licenses/>.

package hub

import (
	"strings"

	ircv4 "gopkg.in/irc.v4"
)

// What we say to a network's services is not kept. "/msg NickServ IDENTIFY
// <password>", REGISTER, GHOST, a channel password for ChanServ, AUTH for
// Q: these are how accounts are used by hand, and a stored copy would sit
// in scrollback and full-text search for as long as the history does.
//
// The rule goes by the wire target, not by a list of verbs: a list is never
// complete (every services package has its own), and a message addressed
// to a services name can only be one of OURS — we never see anyone else's.
// So such a line is stored with its body replaced, whichever way it reaches
// storage: our own send on a server without echo-message (persistOwn), the
// server's echo, or a later history replay (storeMessage). What services
// answer is kept as usual.
//
// Rows stored before this rule are not rewritten.

// servicesPlaceholder stands in for the body of a message to services.
const servicesPlaceholder = "[message to network services — not stored]"

// servicesNames are the services bots recognised, lower-case: the names the
// common services packages (Anope, Atheme, X3/srvx, Ergo, …) use. An
// explicit list, not "anything ending in serv" — that would also swallow a
// conversation with an ordinary user who happens to be called Observ. A
// network with a differently named bot is not covered until it is listed.
var servicesNames = map[string]bool{
	"nickserv": true, "chanserv": true, "authserv": true, "userserv": true,
	"saslserv": true, "operserv": true, "memoserv": true, "hostserv": true,
	"botserv": true, "groupserv": true, "helpserv": true, "infoserv": true,
}

// servicesTarget reports whether a message target names a services bot: one
// of servicesNames, with or without "@server", or the "Q@…" / "X@…" forms
// QuakeNet and Undernet use for authentication. A bare "Q" or "X" is not
// taken for one: it is also an ordinary nick.
func servicesTarget(target string) bool {
	name, server, addressed := strings.Cut(strings.ToLower(target), "@")
	if servicesNames[name] {
		return true
	}
	return addressed && server != "" && (name == "q" || name == "x")
}

// servicesText returns what to keep of a message body sent to target.
func servicesText(target, text string) string {
	if servicesTarget(target) {
		return servicesPlaceholder
	}
	return text
}

// scrubServices returns m, or — for a PRIVMSG/NOTICE addressed to services
// — a copy with its body replaced (tags, prefix and target are kept, so the
// row still files, dedups and sorts as the original would).
func scrubServices(m *ircv4.Message) *ircv4.Message {
	if (m.Command != "PRIVMSG" && m.Command != "NOTICE") || len(m.Params) < 2 || !servicesTarget(m.Params[0]) {
		return m
	}
	c := *m
	c.Params = append([]string(nil), m.Params...)
	c.Params[len(c.Params)-1] = servicesPlaceholder
	return &c
}
