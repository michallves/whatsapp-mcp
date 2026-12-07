package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
)

// Send allowlist: a hard, code-level lock for restricted bridge instances.
//
// When WHATSAPP_SEND_ALLOWLIST is set (comma separated phone numbers or JIDs),
// every outbound action of this bridge may only target those contacts. Any
// other destination is refused with 403, and endpoints that could reach other
// people (groups, contacts, profile) are disabled. Unset or empty means no
// restriction, so existing instances keep behaving as before.

var sendGuard = newSendGuardFromEnv(os.Getenv("WHATSAPP_SEND_ALLOWLIST"))

type sendAllowlist struct {
	users map[string]struct{}
}

func newSendGuardFromEnv(raw string) *sendAllowlist {
	users := map[string]struct{}{}
	for _, item := range strings.Split(raw, ",") {
		if u := normalizeGuardUser(item); u != "" {
			users[u] = struct{}{}
		}
	}
	if len(users) == 0 {
		return nil
	}
	return &sendAllowlist{users: users}
}

// normalizeGuardUser reduces "+55 85 9...", "5585...@s.whatsapp.net" and
// "123:4@lid" to the bare user part. Group JIDs keep their server suffix so
// they can never match a phone number.
func normalizeGuardUser(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	user, server := s, ""
	if i := strings.Index(s, "@"); i >= 0 {
		user, server = s[:i], s[i+1:]
	}
	if server == "g.us" || server == "newsletter" || server == "broadcast" {
		return ""
	}
	if i := strings.Index(user, ":"); i >= 0 {
		user = user[:i]
	}
	user = strings.TrimPrefix(user, "+")
	user = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(user)
	return user
}

func (g *sendAllowlist) allows(recipient string) bool {
	if g == nil {
		return true
	}
	u := normalizeGuardUser(recipient)
	if u == "" {
		return false
	}
	_, ok := g.users[u]
	return ok
}

var guardSendPaths = map[string]bool{
	"/api/send":              true,
	"/api/react":             true,
	"/api/typing":            true,
	"/api/interactive-reply": true,
	"/api/delete-message":    true,
	"/api/edit-message":      true,
	"/api/send-poll":         true,
	"/api/send-contact":      true,
	"/api/send-sticker":      true,
	"/api/send-event":        true,
	"/api/send-pix":          true,
	"/api/poll-results":      true,
	"/api/event-responses":   true,
}

var guardPassPaths = map[string]bool{
	"/api/health":    true,
	"/api/download":  true,
	"/api/mark-read": true,
	"/api/history":   true,
}

func guardDeny(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": false,
		"message": msg,
	})
}

// withSendGuard wraps a handler. It is fail-closed: on a restricted instance
// any path that is not explicitly listed is refused.
func withSendGuard(g *sendAllowlist, h http.HandlerFunc) http.HandlerFunc {
	if g == nil {
		return h
	}
	return func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if guardPassPaths[path] {
			h(w, r)
			return
		}
		if !guardSendPaths[path] {
			guardDeny(w, "endpoint disabled on this restricted instance")
			return
		}
		if r.Method != http.MethodPost {
			h(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 12<<20))
		if err != nil {
			guardDeny(w, "unreadable request body")
			return
		}
		var probe struct {
			Recipient string `json:"recipient"`
		}
		if err := json.Unmarshal(body, &probe); err != nil || !g.allows(probe.Recipient) {
			guardDeny(w, "recipient not in send allowlist")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		h(w, r)
	}
}
