package main

import (
	"encoding/base64"
	"testing"
)

func TestBuildQRResponseStates(t *testing.T) {
	p := &pairingTracker{state: pairingStateWaiting}
	if r := buildQRResponse(p, false); r.State != pairingStateWaiting || r.Base64 != "" {
		t.Fatalf("waiting: %+v", r)
	}
	p.setCode("2@abc,def,ghi")
	r := buildQRResponse(p, false)
	if r.State != pairingStateQR || r.Code != "2@abc,def,ghi" || r.UpdatedAt == 0 {
		t.Fatalf("qr: %+v", r)
	}
	png, err := base64.StdEncoding.DecodeString(r.Base64)
	if err != nil || len(png) < 8 || string(png[1:4]) != "PNG" {
		t.Fatalf("base64 is not a PNG: %v", err)
	}
	p.setState(pairingStateTimeout)
	if r := buildQRResponse(p, false); r.State != pairingStateTimeout || r.Code != "" || r.Base64 != "" {
		t.Fatalf("timeout must drop the code: %+v", r)
	}
	p.setCode("2@new")
	if r := buildQRResponse(p, true); r.State != pairingStateConnected || r.Code != "" || !r.Connected {
		t.Fatalf("connected must hide the code: %+v", r)
	}
}
