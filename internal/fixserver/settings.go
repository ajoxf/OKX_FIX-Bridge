// Package fixserver is the FIX 4.4 acceptor facing the oneZero Hub. It hosts
// the Quote, Trade and (optional) DropCopy sessions, mirroring the dual-session
// layout of a oneZero "ONEZERO" provider (separate CompIDs and ports, TLS,
// Logon password in tag 554).
package fixserver

import (
	"fmt"
	"strconv"

	"github.com/quickfixgo/quickfix"
	qcfg "github.com/quickfixgo/quickfix/config"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/config"
)

// BuildSettings converts the bridge config into quickfixgo acceptor settings.
func BuildSettings(c *config.Config) (*quickfix.Settings, error) {
	s := quickfix.NewSettings()
	g := s.GlobalSettings()
	g.Set(qcfg.BeginString, c.FIX.BeginString)
	g.Set(qcfg.HeartBtInt, strconv.Itoa(c.FIX.HeartBtInt))
	g.Set(qcfg.FileStorePath, c.FIX.StoreDir)
	g.Set(qcfg.FileLogPath, c.FIX.LogDir)
	g.Set(qcfg.FileStoreSync, "Y") // fsync every message: no lost sequence numbers
	g.Set(qcfg.TimeStampPrecision, "MILLIS")
	g.Set(qcfg.ResetOnLogon, "N")
	g.Set(qcfg.ResetOnLogout, "N")
	g.Set(qcfg.ResetOnDisconnect, "N")
	// Crypto trades around the clock: the session never closes on a schedule.
	g.Set(qcfg.StartTime, "00:00:00")
	g.Set(qcfg.EndTime, "00:00:00")
	if c.FIX.DataDictionary != "" {
		g.Set(qcfg.DataDictionary, c.FIX.DataDictionary)
	}
	if c.FIX.TLS.Enabled {
		g.Set(qcfg.SocketPrivateKeyFile, c.FIX.TLS.KeyFile)
		g.Set(qcfg.SocketCertificateFile, c.FIX.TLS.CertFile)
		g.Set(qcfg.SocketMinimumTLSVersion, "TLS12")
		if c.FIX.TLS.CAFile != "" {
			g.Set(qcfg.SocketCAFile, c.FIX.TLS.CAFile)
		}
	}
	for _, sess := range c.FIX.Sessions {
		ss := quickfix.NewSessionSettings()
		ss.Set(qcfg.BeginString, c.FIX.BeginStringOf(sess))
		if dd := c.FIX.DictionaryOf(sess); dd != "" {
			ss.Set(qcfg.DataDictionary, dd)
		}
		if sess.Dialect == config.DialectFXCubic {
			// FXCubic FIX API 3.1.1: both sessions reset sequence numbers
			// at every Logon (141=Y). Outbound Trade messages are still
			// stored until the next Logon: the store is how a promoted node
			// knows which reports were already sent.
			ss.Set(qcfg.ResetOnLogon, "Y")
		}
		ss.Set(qcfg.SenderCompID, sess.SenderCompID)
		ss.Set(qcfg.TargetCompID, sess.TargetCompID)
		ss.Set(qcfg.SocketAcceptPort, strconv.Itoa(sess.Port))
		if sess.Role == config.RoleQuote {
			// Market data is never resent: a ResendRequest on the Quote
			// session is answered with one gap fill.
			ss.Set(qcfg.PersistMessages, "N")
		}
		if _, err := s.AddSession(ss); err != nil {
			return nil, fmt.Errorf("add %s session: %w", sess.Role, err)
		}
	}
	return s, nil
}
