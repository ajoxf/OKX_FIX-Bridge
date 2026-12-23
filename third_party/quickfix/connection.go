// Copyright (c) quickfixengine.org  All rights reserved.
//
// This file may be distributed under the terms of the quickfixengine.org
// license as defined by quickfixengine.org and appearing in the file
// LICENSE included in the packaging of this file.
//
// This file is provided AS IS with NO WARRANTY OF ANY KIND, INCLUDING
// THE WARRANTY OF DESIGN, MERCHANTABILITY AND FITNESS FOR A
// PARTICULAR PURPOSE.
//
// See http://www.quickfixengine.org/LICENSE for licensing information.
//
// Contact ask@quickfixengine.org if any conditions of this licensing
// are not clear to you.

package quickfix

import "io"

// OutChanCapacity is the outbound message buffer between a session and its
// socket writer.
//
// okx-fix-bridge patch: upstream v0.9.13 uses an unbuffered channel. The
// session sends to it without blocking and, when the writer is busy in a
// socket write, re-queues and retries at once, so under a burst of outbound
// messages the session loop spins at 100% CPU (measured: most of the
// bridge's CPU in session.run / CheckSessionTime). A buffer lets those sends
// succeed; the spin remains only as back-pressure when 1024 messages wait.
const OutChanCapacity = 1024

func writeLoop(connection io.Writer, messageOut chan []byte, log Log) {
	for {
		msg, ok := <-messageOut
		if !ok {
			return
		}

		if _, err := connection.Write(msg); err != nil {
			log.OnEvent(err.Error())
		}
	}
}

func readLoop(parser *parser, msgIn chan fixIn, log Log) {
	defer close(msgIn)

	for {
		msg, err := parser.ReadMessage()
		if err != nil {
			log.OnEvent(err.Error())
			return
		}
		msgIn <- fixIn{msg, parser.lastRead}
	}
}
