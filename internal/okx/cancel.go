package okx

import "strings"

// cancelSourceText is a fallback map for OKX cancelSource codes, used only
// when OKX sends no cancelSourceReason text (its own text is always
// preferred). Codes 0, 1, 14, 15, 20, 31, 32, 34, 35 and 44 are from the
// order channel's table in OKX's v5 docs (checked 2026-12-24); 10, 36, 38
// and 39 are from OKX's API changelog (docs-v5/log_en). Unknown codes are
// reported as "cancelled by OKX (cancelSource N)".
var cancelSourceText = map[string]string{
	"0":  "cancelled by OKX system",
	"1":  "cancelled by user",
	"10": "option contract expired",
	"14": "IOC order: unfilled part cancelled",
	"15": "order price beyond the OKX price limit",
	"20": "Cancel All After triggered (heartbeat to OKX stopped)",
	"31": "post-only order would have taken liquidity",
	"32": "self-trade prevention",
	"34": "insufficient margin to settle the order",
	"35": "cancelled: insufficient margin after another order",
	"44": "insufficient balance of this crypto for auto conversion",
	"36": "TP limit order cancelled because the SL order triggered",
	"38": "market maker protection orders cancelled",
	"39": "cancelled: market maker protection triggered",
}

// ExplainCancel turns OKX's cancel fields into text for FIX tag 58. It
// prefers OKX's own cancelSourceReason and falls back to the code map.
func ExplainCancel(cancelSource, cancelSourceReason string) string {
	reason := strings.TrimSpace(cancelSourceReason)
	if reason != "" {
		if cancelSource != "" {
			return reason + " (OKX cancelSource " + cancelSource + ")"
		}
		return reason
	}
	if t, ok := cancelSourceText[cancelSource]; ok {
		return t + " (OKX cancelSource " + cancelSource + ")"
	}
	if cancelSource != "" {
		return "cancelled by OKX (cancelSource " + cancelSource + ")"
	}
	return "cancelled by OKX"
}

// ExplainReject formats an OKX sCode/sMsg pair for FIX tag 58.
func ExplainReject(sCode, sMsg string) string {
	sMsg = strings.TrimSpace(sMsg)
	switch {
	case sCode != "" && sMsg != "":
		return "OKX " + sCode + ": " + sMsg
	case sCode != "":
		return "OKX error " + sCode
	case sMsg != "":
		return "OKX: " + sMsg
	}
	return "rejected by OKX"
}

// IsRateLimited reports whether an OKX code is a rate-limit error. OKX signals
// rate limits both as HTTP 429 and as JSON codes 50011 / 50013.
func IsRateLimited(code string) bool { return code == "50011" || code == "50013" }
