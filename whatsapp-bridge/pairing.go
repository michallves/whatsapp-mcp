package main

// Pairing state and QR image for the REST API (GET /api/qr).
//
// The bridge used to print the QR code only to the terminal. A caller that
// manages the bridge (for example a gateway creating one instance per
// business) needs the current code and the pairing state over HTTP.

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"rsc.io/qr"
)

const (
	pairingStateWaiting   = "waiting"
	pairingStateQR        = "qr"
	pairingStateConnected = "connected"
	pairingStateTimeout   = "timeout"
)

type pairingTracker struct {
	mu        sync.Mutex
	state     string
	code      string
	updatedAt time.Time
}

var pairing = &pairingTracker{state: pairingStateWaiting}

func (p *pairingTracker) setCode(code string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state, p.code, p.updatedAt = pairingStateQR, code, time.Now()
	if img, err := qrPNGBase64(code); err == nil {
		emitGatewayEvent("qrcode.updated", map[string]interface{}{"qrcode": map[string]interface{}{"base64": img, "code": code}})
	}
}

func (p *pairingTracker) setState(state string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state, p.updatedAt = state, time.Now()
	if state != pairingStateQR {
		p.code = ""
	}
}

func (p *pairingTracker) snapshot() (string, string, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state, p.code, p.updatedAt
}

// qrPNGBase64 renders a pairing code as a PNG, base64-encoded (no data: prefix).
func qrPNGBase64(code string) (string, error) {
	c, err := qr.Encode(code, qr.L)
	if err != nil {
		return "", err
	}
	c.Scale = 8
	return base64.StdEncoding.EncodeToString(c.PNG()), nil
}

type qrResponse struct {
	State     string `json:"state"`
	Connected bool   `json:"connected"`
	Code      string `json:"code,omitempty"`
	Base64    string `json:"base64,omitempty"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
}

func buildQRResponse(p *pairingTracker, connected bool) qrResponse {
	state, code, at := p.snapshot()
	if connected {
		state, code = pairingStateConnected, ""
	}
	resp := qrResponse{State: state, Connected: connected}
	if !at.IsZero() {
		resp.UpdatedAt = at.Unix()
	}
	if state == pairingStateQR && code != "" {
		if img, err := qrPNGBase64(code); err == nil {
			resp.Code, resp.Base64 = code, img
		}
	}
	return resp
}

func registerPairingEndpoint(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client) {
	mux.HandleFunc("/api/qr", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(buildQRResponse(pairing, client.IsConnected() && client.Store.ID != nil))
	}))
}
