package okx

import (
	"testing"
	"time"
)

// Reference values computed independently with Python's hmac module.
const testSecret = "22582BD0CFF14C41EDBF1AB98506286D" // OKX docs example secret

func TestSignREST(t *testing.T) {
	ts := time.Date(2020, 12, 8, 9, 8, 57, 715_000_000, time.UTC)
	stamp, sig := SignREST(testSecret, ts, "GET", "/api/v5/account/balance?ccy=BTC", "")
	if stamp != "2020-12-08T09:08:57.715Z" {
		t.Fatalf("timestamp = %s", stamp)
	}
	if want := "HiZhvSfMtWJA3uUIVXV3a/bSXNPCWvYFXoGCVS8V4zY="; sig != want {
		t.Fatalf("signature = %s, want %s", sig, want)
	}
}

func TestRESTTimestampAlwaysUTC(t *testing.T) {
	dubai := time.FixedZone("GST", 4*3600)
	ts := time.Date(2020, 12, 8, 13, 8, 57, 715_000_000, dubai)
	if got := RESTTimestamp(ts); got != "2020-12-08T09:08:57.715Z" {
		t.Fatalf("got %s", got)
	}
}

func TestWSLogin(t *testing.T) {
	a := WSLogin("key", testSecret, "pp", time.Unix(1538054050, 0))
	if a.Timestamp != "1538054050" {
		t.Fatalf("timestamp = %s", a.Timestamp)
	}
	if want := "+LdIr8lkkvhr5hoA3g9TMC0+uQJ849ftAcocA/ouu4M="; a.Sign != want {
		t.Fatalf("sign = %s, want %s", a.Sign, want)
	}
}
