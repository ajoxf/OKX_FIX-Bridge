package okx

import "strings"

// cancelSourceText is a fallback map for OKX cancelSource codes, used only
// when OKX sends no cancelSourceReason text (its own text is always
// preferred). Codes 0, 10, 14, 15, 36, 38 and 39 are from OKX's API changelog
// (docs-v5/log_en); 1 is the user cancel; 20 and 31 are post-only
// would-cross cancels as observed in the ajoxf/Stat_Arb_W3 project. Unknown
// codes are reported as "cancelled by OKX (cancelSource N)".
var cancelSourceText = map[string]string{
	"0":  "cancelled by OKX system",
	"1":  "cancelled by user",
	"10": "option contract expired",
	"14": "IOC order: unfilled part cancelled",
	"15": "order price beyond the OKX price limit",
	"20": "post-only order would have taken liquidity",
	"31": "post-only order would have taken liquidity",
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
