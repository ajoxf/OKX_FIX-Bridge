package okx

import "strings"

// cancelSourceText is a fallback map for OKX cancelSource codes. OKX adds
// codes without documenting them, so its own cancelSourceReason text is
// always preferred. Codes 20/31 are post-only would-cross cancels (at
// placement / shortly after), as observed in the ajoxf/Stat_Arb_W3 project.
var cancelSourceText = map[string]string{
	"0":  "cancelled by user",
	"1":  "cancelled by system",
	"2":  "not matched and cancelled",
	"13": "price limit breached",
	"17": "IOC order: unfilled part cancelled (no liquidity at limit price)",
	"20": "post-only order would have taken liquidity",
	"21": "self-trade prevented",
	"31": "post-only order would have taken liquidity",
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
