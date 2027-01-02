package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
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
	for _, path := range []string{"/api/send-carousel", "/api/send-location"} {
		if c := do(path, `{"recipient":"5585987654321"}`); c != 200 {
			t.Errorf("allowed %s got %d", path, c)
		}
		if c := do(path, `{"recipient":"5585900000000"}`); c != 403 {
			t.Errorf("foreign %s got %d", path, c)
		}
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
	if reached != 3 {
		t.Errorf("handler reached %d times, want 3", reached)
	}
}

func TestSendAllowlistExtraFileWidensAndReloads(t *testing.T) {
	path := t.TempDir() + "/extra.txt"
	g := newSendGuardFromEnv("5585999990000").withExtraFile(path)
	if g.allows("5585911112222@s.whatsapp.net") {
		t.Fatal("contact outside env list and without file must be refused")
	}
	if err := os.WriteFile(path, []byte("5585911112222\n+55 85 93333-4444, 5585955556666@s.whatsapp.net\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.checkedAt = time.Time{}
	for _, jid := range []string{"5585911112222@s.whatsapp.net", "558593333-4444", "5585955556666"} {
		if !g.allows(jid) {
			t.Fatalf("%s should be allowed by the extra file", jid)
		}
	}
	if !g.allows("5585999990000") {
		t.Fatal("env list must keep working")
	}
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	_ = os.Chtimes(path, future, future)
	g.checkedAt = time.Time{}
	if g.allows("5585911112222") {
		t.Fatal("removed contact must be refused after reload")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	g.checkedAt = time.Time{}
	if g.allows("5585955556666") || !g.allows("5585999990000") {
		t.Fatal("missing file means only the env list")
	}
}

func TestSendAllowlistExtraFileNeverUnlocks(t *testing.T) {
	if newSendGuardFromEnv("").withExtraFile("/tmp/whatever") != nil {
		t.Fatal("an unrestricted instance stays unrestricted")
	}
	if len(parseGuardUsers("120363@g.us\n")) != 0 {
		t.Fatal("groups never enter the allowlist")
	}
}

func TestSendGuardSingleGroup(t *testing.T) {
	g := newSendGuardFromEnv("5585999990000").withGroup("120363000000000001@g.us")
	for recipient, want := range map[string]bool{
		"120363000000000001@g.us": true,
		"120363000000000002@g.us": false,
		"120363000000000001":      false,
		"5585999990000":           true,
		"5585999990001":           false,
	} {
		if got := g.allows(recipient); got != want {
			t.Errorf("allows(%q) = %v, want %v", recipient, got, want)
		}
	}
	for _, bad := range []string{"", "*", "120363000000000001@g.us,120363000000000002@g.us", "5585999990001"} {
		if newSendGuardFromEnv("5585999990000").withGroup(bad).group != "" {
			t.Errorf("withGroup(%q) must be ignored", bad)
		}
	}
	if newSendGuardFromEnv("").withGroup("120363000000000001@g.us") != nil {
		t.Error("an open instance stays open")
	}
}
