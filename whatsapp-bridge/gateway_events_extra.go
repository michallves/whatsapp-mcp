package main

// Extra gateway events: delivery/read receipts (messages.update), typing
// presence (presence.update), LID<->phone pairs (lid.map) and the contact list
// (contacts.sync). Same envelope as gateway_events.go.

import (
	"context"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const gatewayContactsPartSize = 500

// receiptGatewayStatus maps a receipt of OUR outgoing message to the status
// words the receiver understands. Empty means: do not emit.
func receiptGatewayStatus(t types.ReceiptType) string {
	switch t {
	case types.ReceiptTypeDelivered:
		return "DELIVERY_ACK"
	case types.ReceiptTypeRead:
		return "READ"
	case types.ReceiptTypePlayed:
		return "PLAYED"
	}
	return ""
}

func emitGatewayReceipt(v *events.Receipt) {
	if !gatewayEventsEnabled() || v.IsFromMe {
		return
	}
	status := receiptGatewayStatus(v.Type)
	if status == "" {
		return
	}
	for _, id := range v.MessageIDs {
		emitGatewayEvent("messages.update", map[string]interface{}{
			"keyId":     string(id),
			"remoteJid": v.Chat.String(),
			"status":    status,
		})
	}
}

// presenceGatewayName maps a chat presence to composing|recording|paused.
func presenceGatewayName(state types.ChatPresence, media types.ChatPresenceMedia) string {
	if state == types.ChatPresencePaused {
		return "paused"
	}
	if media == types.ChatPresenceMediaAudio {
		return "recording"
	}
	return "composing"
}

func emitGatewayPresence(v *events.ChatPresence) {
	if !gatewayEventsEnabled() || v.IsFromMe || v.IsGroup {
		return
	}
	emitGatewayEvent("presence.update", map[string]interface{}{
		"remoteJid": v.Chat.String(),
		"presence":  presenceGatewayName(v.State, v.Media),
		"atMs":      time.Now().UnixMilli(),
	})
}

// emitGatewayLIDMap reports the LID/phone pair carried by an incoming message.
func emitGatewayLIDMap(info types.MessageInfo) {
	if !gatewayEventsEnabled() || info.IsGroup || info.Chat.Server != types.HiddenUserServer {
		return
	}
	alt := info.SenderAlt
	if info.IsFromMe {
		alt = info.RecipientAlt
	}
	if alt.IsEmpty() || alt.Server != types.DefaultUserServer {
		return
	}
	m := map[string]interface{}{"lid": info.Chat.User, "phone": alt.User}
	if info.PushName != "" && !info.IsFromMe {
		m["notify"] = info.PushName
	}
	emitGatewayEvent("lid.map", map[string]interface{}{"mappings": []interface{}{m}})
}

// contactsParts splits items into parts of at most size entries (at least one
// part, so an empty book still reports completion).
func contactsParts(items []map[string]interface{}, size int) [][]map[string]interface{} {
	if size < 1 {
		size = 1
	}
	var parts [][]map[string]interface{}
	for len(items) > size {
		parts = append(parts, items[:size])
		items = items[size:]
	}
	return append(parts, items)
}

// emitGatewayContacts sends the saved contact book as a full sync, in parts.
func emitGatewayContacts(client *whatsmeow.Client) {
	if !gatewayEventsEnabled() || client.Store == nil || client.Store.Contacts == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		all, err := client.Store.Contacts.GetAllContacts(ctx)
		if err != nil {
			return
		}
		var items []map[string]interface{}
		for jid, c := range all {
			if !c.Found || jid.Server == types.GroupServer {
				continue
			}
			name := strings.TrimSpace(c.FullName)
			if name == "" {
				name = strings.TrimSpace(c.FirstName)
			}
			items = append(items, map[string]interface{}{
				"remoteJid": jid.String(), "name": name,
				"pushName": c.PushName, "verifiedName": c.BusinessName,
			})
		}
		parts := contactsParts(items, gatewayContactsPartSize)
		for i, p := range parts {
			postGatewayEvent(gatewayEvent{Event: "contacts.sync", Instance: gatewayInstanceName(),
				Data: map[string]interface{}{
					"contacts": p, "full": true, "part": i + 1, "parts": len(parts), "total": len(items),
				}})
		}
	}()
}

// pollVoteGatewayData is the poll.vote payload: the decrypted choice of one voter,
// so the gateway receiver does not need the poll secret to read votes.
func pollVoteGatewayData(info types.MessageInfo, pollID string, options []string) map[string]interface{} {
	data := map[string]interface{}{
		"key":           gatewayKey(info),
		"pollMessageId": pollID,
		"options":       append([]string{}, options...),
		"voter":         info.Sender.ToNonAD().String(),
	}
	if !info.SenderAlt.IsEmpty() {
		data["voterAlt"] = info.SenderAlt.ToNonAD().String()
	}
	return data
}

func emitGatewayPollVote(info types.MessageInfo, pollID string, options []string) {
	if !gatewayEventsEnabled() {
		return
	}
	emitGatewayEvent("poll.vote", pollVoteGatewayData(info, pollID, options))
}
