package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

var errPollUnavailable = errors.New("poll not available on this device")

// PollVoteRequest is the body of POST /api/vote-poll. Options holds the names
// of every option the account ends up choosing; an empty list removes the vote.
type PollVoteRequest struct {
	Recipient string   `json:"recipient"`
	MessageID string   `json:"message_id"`
	FromMe    bool     `json:"from_me"`
	SenderJID string   `json:"sender_jid"`
	Options   []string `json:"options"`
}

func (store *MessageStore) pollSelectable(pollID string) (int, error) {
	var n int
	err := store.db.QueryRow(`SELECT selectable_count FROM polls WHERE message_id = ?`, pollID).Scan(&n)
	return n, err
}

// checkPollChoice returns the distinct chosen names, refusing names that are
// not in the poll and more choices than it accepts (selectable 0 = no limit).
func checkPollChoice(available []string, selectable int, chosen []string) ([]string, error) {
	known := make(map[string]bool, len(available))
	for _, name := range available {
		known[name] = true
	}
	out := make([]string, 0, len(chosen))
	seen := map[string]bool{}
	for _, name := range chosen {
		if !known[name] {
			return nil, fmt.Errorf("unknown poll option %q", name)
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if selectable > 0 && len(out) > selectable {
		return nil, fmt.Errorf("this poll accepts at most %d option(s)", selectable)
	}
	return out, nil
}

// pollCreatorCandidates lists the identities the poll may have been stored
// under. Our own polls can be under the phone or the LID of the account.
func pollCreatorCandidates(req PollVoteRequest, chat, ownPN, ownLID types.JID) ([]types.JID, error) {
	if req.FromMe {
		var own []types.JID
		for _, jid := range []types.JID{ownLID, ownPN} {
			if !jid.IsEmpty() {
				own = append(own, jid.ToNonAD())
			}
		}
		if len(own) == 0 {
			return nil, errors.New("not logged in")
		}
		return own, nil
	}
	if user := strings.TrimSpace(req.SenderJID); user != "" && !strings.Contains(user, "@") {
		// The message table keeps only the user part, which may be a LID or a phone.
		return []types.JID{types.NewJID(user, types.HiddenUserServer), types.NewJID(user, types.DefaultUserServer)}, nil
	}
	if strings.TrimSpace(req.SenderJID) != "" {
		sender, err := types.ParseJID(req.SenderJID)
		if err != nil || sender.User == "" {
			return nil, errors.New("invalid sender_jid")
		}
		return []types.JID{sender.ToNonAD()}, nil
	}
	if chat.Server == types.GroupServer {
		return nil, errors.New("sender_jid is required for group polls when from_me is false")
	}
	return []types.JID{chat.ToNonAD()}, nil
}

func creatorsOf(client *whatsmeow.Client, recipient, sender string, fromMe bool) ([]types.JID, error) {
	if !strings.Contains(recipient, "@") {
		recipient += "@" + types.DefaultUserServer
	}
	chat, err := types.ParseJID(recipient)
	if err != nil {
		return nil, errors.New("invalid recipient")
	}
	return pollCreatorCandidates(PollVoteRequest{SenderJID: sender, FromMe: fromMe}, chat, client.Store.GetJID(), client.Store.GetLID())
}

func castPollVote(ctx context.Context, client *whatsmeow.Client, store *MessageStore, req PollVoteRequest, creators []types.JID, chosen []string) (sentRich, error) {
	target, err := resolveRecipientJID(client, req.Recipient)
	if err != nil {
		return sentRich{}, err
	}
	for _, creator := range creators {
		secret, stored, err := client.Store.MsgSecrets.GetMessageSecret(ctx, target, creator, req.MessageID)
		if err != nil {
			return sentRich{}, err
		}
		if len(secret) == 0 {
			continue
		}
		info := &types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat: target, Sender: stored, IsFromMe: req.FromMe, IsGroup: target.Server == types.GroupServer,
			},
			ID: req.MessageID,
		}
		msg, err := client.BuildPollVote(ctx, info, chosen)
		if err != nil {
			return sentRich{}, err
		}
		// A vote is not a chat message, so nothing goes to the message table.
		sent, err := sendRichMessage(client, nil, target.String(), msg, "", "")
		if err != nil {
			return sentRich{}, err
		}
		if err := store.SavePollVote(req.MessageID, client.Store.ID.User, chosen, time.Now()); err != nil {
			fmt.Printf("Warning: failed to store own poll vote: %v\n", err)
		}
		return sent, nil
	}
	return sentRich{}, errPollUnavailable
}

func registerPollVoteEndpoint(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, store *MessageStore) {
	mux.HandleFunc("/api/vote-poll", auth(func(w http.ResponseWriter, r *http.Request) {
		var req PollVoteRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		bad := func(status int, message string) {
			writeJSON(w, status, richSendResult{Message: message})
		}
		if req.Recipient == "" || req.MessageID == "" {
			bad(http.StatusBadRequest, "recipient and message_id are required")
			return
		}
		if !sendGuard.allows(req.Recipient) {
			bad(http.StatusForbidden, "recipient not in send allowlist")
			return
		}
		available, err := store.pollOptions(req.MessageID)
		if err != nil {
			bad(http.StatusNotFound, errPollUnavailable.Error())
			return
		}
		selectable, err := store.pollSelectable(req.MessageID)
		if err != nil {
			bad(http.StatusNotFound, errPollUnavailable.Error())
			return
		}
		chosen, err := checkPollChoice(available, selectable, req.Options)
		if err != nil {
			bad(http.StatusBadRequest, err.Error())
			return
		}
		if !client.IsConnected() || client.Store.ID == nil {
			bad(http.StatusServiceUnavailable, "not connected to WhatsApp")
			return
		}
		creators, err := creatorsOf(client, req.Recipient, req.SenderJID, req.FromMe)
		if err != nil {
			bad(http.StatusBadRequest, err.Error())
			return
		}
		sent, err := castPollVote(r.Context(), client, store, req, creators, chosen)
		if errors.Is(err, errPollUnavailable) {
			bad(http.StatusNotFound, err.Error())
			return
		}
		writeRich(w, sent, err, "poll vote")
	}))
}
