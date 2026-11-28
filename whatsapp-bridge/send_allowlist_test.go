package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSendGuardAllows(t *testing.T) {
	g := newSendGuardFromEnv("+55 85 98765-4321, 111222333@lid")
	cases := map[string]bool{
		"5585987654321":                  true,
		"5585987654321@s.whatsapp.net":   true,
		"5585987654321:7@s.whatsapp.net": true,
		"111222333@lid":                  true,
		"5585900000000":                  false,
		"120363023619200265@g.us":        false,
		"":                               false,
	}
	for in, want := range cases {
		if got := g.allows(in); got != want {
			t.Errorf("allows(%q)=%v want %v", in, got, want)
		}
	}
	if !newSendGuardFromEnv("").allows("anyone") {
		t.Error("nil guard must allow everything")
	}
}

func TestSendGuardMiddleware(t *testing.T) {
	g := newSendGuardFromEnv("5585987654321")
	reached := 0
	h := withSendGuard(g, func(w http.ResponseWriter, r *http.Request) { reached++ })
	do := func(path, body string) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec.Code
	}
	if c := do("/api/send", `{"recipient":"5585987654321","message":"oi"}`); c != 200 {
		t.Errorf("allowed send got %d", c)
	}
	if c := do("/api/send", `{"recipient":"5585900000000","message":"oi"}`); c != 403 {
		t.Errorf("foreign send got %d", c)
	}
	if c := do("/api/send", `{"recipient":"120363023619200265@g.us","message":"oi"}`); c != 403 {
		t.Errorf("group send got %d", c)
	}
	if c := do("/api/send", `not json`); c != 403 {
		t.Errorf("bad body got %d", c)
	}
	if c := do("/api/group-manage", `{}`); c != 403 {
		t.Errorf("group-manage got %d", c)
	}
	if c := do("/api/contact-edit", `{}`); c != 403 {
		t.Errorf("contact-edit got %d", c)
	}
	if c := do("/api/react", `{"recipient":"5585900000000"}`); c != 403 {
		t.Errorf("foreign react got %d", c)
	}
	if reached != 1 {
		t.Errorf("handler reached %d times, want 1", reached)
	}
}
