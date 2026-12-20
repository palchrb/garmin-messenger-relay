package relay

import (
	"strings"
	"testing"

	gm "github.com/palchrb/garmin-messenger-relay/internal/hermes"
)

func TestSatelliteMarking(t *testing.T) {
	from := "+4712345678"
	sat, net := gm.SentViaSatellite, gm.SentViaInternet

	cfg := DefaultConfig()
	r := &Relay{cfg: &cfg}

	satMsg := gm.MessageModel{From: &from, SentVia: &sat}
	if s := r.buildSubject(satMsg); !strings.HasPrefix(s, "\U0001F6F0\uFE0F [InReach]") {
		t.Errorf("satellite subject = %q, want 🛰️ prefix", s)
	}
	if b := r.buildEmailBody(satMsg); !strings.Contains(b, "Sent via: Satellite\n") {
		t.Errorf("body missing sent-via line: %q", b)
	}

	if s := r.buildSubject(gm.MessageModel{From: &from, SentVia: &net}); strings.Contains(s, "\U0001F6F0") {
		t.Errorf("internet message marked as satellite: %q", s)
	}

	cfg.Forwarding.MarkSatellite = false
	if s := r.buildSubject(satMsg); strings.Contains(s, "\U0001F6F0") {
		t.Errorf("marking not disabled by config: %q", s)
	}
}
