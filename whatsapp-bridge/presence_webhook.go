package main

import (
	"context"
	"os"
	"strings"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// presenceWatchList reads WEBHOOK_PRESENCE_JIDS: the chats whose typing state
// is forwarded to the webhook. Empty means the feature is off.
func presenceWatchList() []types.JID {
	var jids []types.JID
	for _, raw := range strings.Split(os.Getenv("WEBHOOK_PRESENCE_JIDS"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		jid, err := types.ParseJID(raw)
		if err != nil {
			continue
		}
		jids = append(jids, jid.ToNonAD())
	}
	return jids
}

func presenceWatched(watch []types.JID, chat types.JID) bool {
	chat = chat.ToNonAD()
	for _, jid := range watch {
		if jid == chat {
			return true
		}
	}
	return false
}

// subscribeWatchedPresence marks the account available (WhatsApp only sends
// chat presence to online clients) and subscribes to each watched chat.
func subscribeWatchedPresence(client *whatsmeow.Client, logger interface{ Warnf(string, ...interface{}) }) {
	watch := presenceWatchList()
	if len(watch) == 0 {
		return
	}
	ctx := context.Background()
	if err := client.SendPresence(ctx, types.PresenceAvailable); err != nil {
		logger.Warnf("presence: could not mark available: %v", err)
	}
	for _, jid := range watch {
		if err := client.SubscribePresence(ctx, jid); err != nil {
			logger.Warnf("presence: could not subscribe to %s: %v", jid, err)
		}
	}
}

// presencePayload turns a chat presence event into a webhook payload, or nil
// when the chat is not watched. Content is "composing" or "paused"; MediaType
// is "audio" while the owner records a voice note.
func presencePayload(watch []types.JID, evt *events.ChatPresence) *WebhookPayload {
	if evt == nil || evt.IsFromMe || evt.IsGroup || !presenceWatched(watch, evt.Chat) {
		return nil
	}
	return &WebhookPayload{
		EventType: "presence",
		Sender:    evt.Sender.ToNonAD().String(),
		Content:   string(evt.State),
		ChatJID:   evt.Chat.ToNonAD().String(),
		MediaType: string(evt.Media),
	}
}

func forwardChatPresence(evt *events.ChatPresence) {
	if !webhooksEnabled() {
		return
	}
	if payload := presencePayload(presenceWatchList(), evt); payload != nil {
		go sendWebhookPayload(*payload)
	}
}
