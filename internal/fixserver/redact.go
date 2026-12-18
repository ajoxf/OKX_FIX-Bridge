package fixserver

import (
	"bytes"

	"github.com/quickfixgo/quickfix"
)

// sensitiveTags are replaced with "***" before any FIX message is logged.
// 554 = Password, 925 = NewPassword.
var sensitiveTags = [][]byte{[]byte("554="), []byte("925=")}

// RedactFIX masks the values of sensitive tags in a raw FIX message.
func RedactFIX(msg []byte) []byte {
	out := msg
	copied := false
	for _, tag := range sensitiveTags {
		start := 0
		for {
			i := indexTag(out[start:], tag)
			if i < 0 {
				break
			}
			i += start
			v := i + len(tag)
			end := bytes.IndexByte(out[v:], 0x01)
			if end < 0 {
				end = len(out) - v
			}
			if !copied {
				out = append([]byte(nil), out...)
				copied = true
			}
			out = append(out[:v], append([]byte("***"), out[v+end:]...)...)
			start = v + 3
		}
	}
	return out
}

// indexTag finds tag at the start of a field (beginning of message or right
// after SOH), so "1554=" is never mistaken for "554=".
func indexTag(b, tag []byte) int {
	off := 0
	for {
		i := bytes.Index(b[off:], tag)
		if i < 0 {
			return -1
		}
		i += off
		if i == 0 || b[i-1] == 0x01 {
			return i
		}
		off = i + 1
	}
}

type redactingLogFactory struct{ inner quickfix.LogFactory }

func (f redactingLogFactory) Create() (quickfix.Log, error) {
	l, err := f.inner.Create()
	return redactingLog{l}, err
}

func (f redactingLogFactory) CreateSessionLog(id quickfix.SessionID) (quickfix.Log, error) {
	l, err := f.inner.CreateSessionLog(id)
	return redactingLog{l}, err
}

type redactingLog struct{ inner quickfix.Log }

func (l redactingLog) OnIncoming(b []byte)                 { l.inner.OnIncoming(RedactFIX(b)) }
func (l redactingLog) OnOutgoing(b []byte)                 { l.inner.OnOutgoing(RedactFIX(b)) }
func (l redactingLog) OnEvent(s string)                    { l.inner.OnEvent(s) }
func (l redactingLog) OnEventf(f string, a ...interface{}) { l.inner.OnEventf(f, a...) }
