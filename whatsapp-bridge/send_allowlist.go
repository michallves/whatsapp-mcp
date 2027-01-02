package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Send allowlist: a hard, code-level lock for restricted bridge instances.
//
// When WHATSAPP_SEND_ALLOWLIST is set (comma separated phone numbers or JIDs),
// every outbound action of this bridge may only target those contacts. Any
// other destination is refused with 403, and endpoints that could reach other
// people (groups, contacts, profile) are disabled. Unset or empty means no
// restriction, so existing instances keep behaving as before.
//
// WHATSAPP_SEND_ALLOWLIST_FILE optionally names a file with extra contacts
// (one per line or comma separated). It only widens a restricted instance,
// never turns the lock off, and is re-read when its modification time changes.
//
// Groups never enter through the two lists above. WHATSAPP_SEND_ALLOWLIST_GROUP
// names, by its full JID, the single group a restricted instance may write to.

var sendGuard = newSendGuardFromEnv(os.Getenv("WHATSAPP_SEND_ALLOWLIST")).
	withExtraFile(os.Getenv("WHATSAPP_SEND_ALLOWLIST_FILE")).
	withGroup(os.Getenv("WHATSAPP_SEND_ALLOWLIST_GROUP"))

const extraFileCheckEvery = 2 * time.Second

var singleGroupJID = regexp.MustCompile(`^[0-9-]+@g\.us$`)

type sendAllowlist struct {
	users map[string]struct{}
	group string

	extraPath string
	mu        sync.Mutex
	extra     map[string]struct{}
	extraMod  time.Time
	checkedAt time.Time
}

func parseGuardUsers(raw string) map[string]struct{} {
	users := map[string]struct{}{}
	for _, item := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if u := normalizeGuardUser(item); u != "" {
			users[u] = struct{}{}
		}
	}
	return users
}

func newSendGuardFromEnv(raw string) *sendAllowlist {
	users := parseGuardUsers(raw)
	if len(users) == 0 {
		return nil
	}
	return &sendAllowlist{users: users}
}

func (g *sendAllowlist) withExtraFile(path string) *sendAllowlist {
	if g == nil {
		return nil
	}
	g.extraPath = strings.TrimSpace(path)
	return g
}

func (g *sendAllowlist) withGroup(jid string) *sendAllowlist {
	if g == nil {
		return nil
	}
	if jid = strings.TrimSpace(jid); singleGroupJID.MatchString(jid) {
		g.group = jid
	}
	return g
}

func (g *sendAllowlist) extraAllows(user string) bool {
	if g.extraPath == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if now.Sub(g.checkedAt) >= extraFileCheckEvery || g.checkedAt.IsZero() {
		g.checkedAt = now
		info, err := os.Stat(g.extraPath)
		switch {
		case err != nil:
			g.extra, g.extraMod = nil, time.Time{}
		case !info.ModTime().Equal(g.extraMod):
			if data, readErr := os.ReadFile(g.extraPath); readErr == nil {
				g.extra, g.extraMod = parseGuardUsers(string(data)), info.ModTime()
			}
		}
	}
	_, ok := g.extra[user]
	return ok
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
	if g.group != "" && strings.TrimSpace(recipient) == g.group {
		return true
	}
	u := normalizeGuardUser(recipient)
	if u == "" {
		return false
	}
	if _, ok := g.users[u]; ok {
		return true
	}
	return g.extraAllows(u)
}

var guardSendPaths = map[string]bool{
	"/api/send":              true,
	"/api/react":             true,
	"/api/typing":            true,
	"/api/interactive-reply": true,
	"/api/flow/open":         true,
	"/api/flow/submit":       true,
	"/api/delete-message":    true,
	"/api/edit-message":      true,
	"/api/send-poll":         true,
	"/api/vote-poll":         true,
	"/api/respond-event":     true,
	"/api/chat-state":        true,
	"/api/send-contact":      true,
	"/api/send-sticker":      true,
	"/api/send-event":        true,
	"/api/send-pix":          true,
	"/api/send-buttons":      true,
	"/api/send-carousel":     true,
	"/api/send-location":     true,
	"/api/chat-label":        true,
	"/api/send-order-pix":    true,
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
