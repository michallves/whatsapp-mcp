package main

// Actions the account takes on existing chats and events, as in the app.
//
//   POST /api/respond-event  {recipient, message_id, from_me?, sender_jid?, response, extra_guests?}
//   POST /api/chat-state     {recipient, action, mute_hours?}

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/util/gcmutil"
	"google.golang.org/protobuf/proto"
)

const (
	chatStateTimeout = 30 * time.Second
	maxExtraGuests   = 10
	maxMuteHours     = 24 * 365
)

var errEventUnavailable = errors.New("event not available on this device")

var eventResponseTypes = map[string]waE2E.EventResponseMessage_EventResponseType{
	"going":     waE2E.EventResponseMessage_GOING,
	"not_going": waE2E.EventResponseMessage_NOT_GOING,
	"maybe":     waE2E.EventResponseMessage_MAYBE,
}

// EventRespondRequest is the body of POST /api/respond-event.
type EventRespondRequest struct {
	Recipient   string `json:"recipient"`
	MessageID   string `json:"message_id"`
	FromMe      bool   `json:"from_me"`
	SenderJID   string `json:"sender_jid"`
	Response    string `json:"response"`
	ExtraGuests int32  `json:"extra_guests"`
}

func encryptEventResponse(info types.MessageInfo, responder types.JID, secret []byte, resp *waE2E.EventResponseMessage) (*waE2E.Message, error) {
	plaintext, err := proto.Marshal(resp)
	if err != nil {
		return nil, err
	}
	key, aad := eventResponseKey(responder, info.ID, info.Sender, secret)
	iv := make([]byte, 12)
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	payload, err := gcmutil.Encrypt(key, iv, plaintext, aad)
	if err != nil {
		return nil, err
	}
	created := &waCommon.MessageKey{
		RemoteJID: proto.String(info.Chat.String()), FromMe: proto.Bool(info.IsFromMe), ID: proto.String(info.ID),
	}
	if info.IsGroup {
		created.Participant = proto.String(info.Sender.String())
	}
	return &waE2E.Message{EncEventResponseMessage: &waE2E.EncEventResponseMessage{
		EventCreationMessageKey: created, EncPayload: payload, EncIV: iv,
	}}, nil
}

func respondEvent(ctx context.Context, client *whatsmeow.Client, store *MessageStore, req EventRespondRequest, creators []types.JID) (sentRich, error) {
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
		responder := client.Store.GetLID()
		if stored.Server == types.DefaultUserServer {
			responder = client.Store.GetJID()
		}
		info := types.MessageInfo{
			MessageSource: types.MessageSource{
				Chat: target, Sender: stored, IsFromMe: req.FromMe, IsGroup: target.Server == types.GroupServer,
			},
			ID: req.MessageID,
		}
		msg, err := encryptEventResponse(info, responder, secret, &waE2E.EventResponseMessage{
			Response: eventResponseTypes[req.Response].Enum(), TimestampMS: proto.Int64(time.Now().UnixMilli()),
			ExtraGuestCount: proto.Int32(req.ExtraGuests),
		})
		if err != nil {
			return sentRich{}, err
		}
		sent, err := sendRichMessage(client, nil, target.String(), msg, "", "")
		if err != nil {
			return sentRich{}, err
		}
		if err := store.SaveEventResponse(req.MessageID, client.Store.ID.User, req.Response, req.ExtraGuests, time.Now()); err != nil {
			fmt.Printf("Warning: failed to store own event response: %v\n", err)
		}
		return sent, nil
	}
	return sentRich{}, errEventUnavailable
}

// ChatStateRequest is the body of POST /api/chat-state. MuteHours 0 = always.
type ChatStateRequest struct {
	Recipient string `json:"recipient"`
	Action    string `json:"action"`
	MuteHours int    `json:"mute_hours"`
}

func chatStatePatch(target types.JID, req ChatStateRequest) (appstate.PatchInfo, error) {
	switch req.Action {
	case "archive", "unarchive":
		return appstate.BuildArchive(target, req.Action == "archive", time.Time{}, nil), nil
	case "pin", "unpin":
		return appstate.BuildPin(target, req.Action == "pin"), nil
	case "mute", "unmute":
		if req.MuteHours < 0 || req.MuteHours > maxMuteHours {
			return appstate.PatchInfo{}, fmt.Errorf("mute_hours must be 0 to %d", maxMuteHours)
		}
		return appstate.BuildMute(target, req.Action == "mute", time.Duration(req.MuteHours)*time.Hour), nil
	}
	return appstate.PatchInfo{}, errors.New("action must be archive, unarchive, pin, unpin, mute or unmute")
}

func registerAccountActionEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, store *MessageStore) {
	mux.HandleFunc("/api/respond-event", auth(func(w http.ResponseWriter, r *http.Request) {
		var req EventRespondRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		bad := func(status int, message string) { writeJSON(w, status, richSendResult{Message: message}) }
		if req.Recipient == "" || req.MessageID == "" {
			bad(http.StatusBadRequest, "recipient and message_id are required")
			return
		}
		if _, ok := eventResponseTypes[req.Response]; !ok {
			bad(http.StatusBadRequest, "response must be going, not_going or maybe")
			return
		}
		if req.ExtraGuests < 0 || req.ExtraGuests > maxExtraGuests {
			bad(http.StatusBadRequest, fmt.Sprintf("extra_guests must be 0 to %d", maxExtraGuests))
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
		sent, err := respondEvent(r.Context(), client, store, req, creators)
		if errors.Is(err, errEventUnavailable) {
			bad(http.StatusNotFound, err.Error())
			return
		}
		writeRich(w, sent, err, "event response")
	}))

	mux.HandleFunc("/api/chat-state", auth(func(w http.ResponseWriter, r *http.Request) {
		var req ChatStateRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		bad := func(status int, message string) { writeJSON(w, status, richSendResult{Message: message}) }
		if req.Recipient == "" {
			bad(http.StatusBadRequest, "recipient is required")
			return
		}
		if _, err := chatStatePatch(types.EmptyJID, req); err != nil {
			bad(http.StatusBadRequest, err.Error())
			return
		}
		if !client.IsConnected() {
			bad(http.StatusServiceUnavailable, "not connected to WhatsApp")
			return
		}
		target, err := resolveRecipientJID(client, req.Recipient)
		if err != nil {
			bad(http.StatusBadRequest, err.Error())
			return
		}
		patch, _ := chatStatePatch(target, req)
		ctx, cancel := context.WithTimeout(r.Context(), chatStateTimeout)
		defer cancel()
		if err := client.SendAppState(ctx, patch); err != nil {
			bad(http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, richSendResult{Success: true, Message: "chat updated: " + req.Action})
	}))
}
