package okx

import "fmt"

// Endpoints holds the REST base URL and WebSocket URLs for one environment.
type Endpoints struct {
	REST       string
	WSPublic   string
	WSPrivate  string
	WSBusiness string
	// Simulated is true for OKX demo trading: REST requests must carry the
	// header "x-simulated-trading: 1".
	Simulated bool
}

// ResolveEndpoints returns endpoints for an OKX domain. Port 443 is used for
// WebSockets (OKX is retiring 8443). wsHost overrides the WS host; it is
// required for the EEA and US domains until their WS hosts are confirmed.
func ResolveEndpoints(domain string, demo bool, wsHost string) (Endpoints, error) {
	switch domain {
	case "www.okx.com", "eea.okx.com", "us.okx.com":
	default:
		return Endpoints{}, fmt.Errorf("unknown OKX domain %q", domain)
	}
	host := wsHost
	if host == "" {
		switch {
		case demo:
			host = "wspap.okx.com"
		case domain == "www.okx.com":
			host = "ws.okx.com"
		default:
			return Endpoints{}, fmt.Errorf("ws host for %s must be configured explicitly", domain)
		}
	}
	ws := "wss://" + host + ":443/ws/v5/"
	// OKX recommends openapi.okx.com for global REST (changelog 2026-05-20;
	// www.okx.com keeps working); demo REST uses the same host with the
	// x-simulated-trading header. Regional domains are unchanged.
	rest := "https://" + domain
	if domain == "www.okx.com" {
		rest = "https://openapi.okx.com"
	}
	return Endpoints{
		REST:       rest,
		WSPublic:   ws + "public",
		WSPrivate:  ws + "private",
		WSBusiness: ws + "business",
		Simulated:  demo,
	}, nil
}
