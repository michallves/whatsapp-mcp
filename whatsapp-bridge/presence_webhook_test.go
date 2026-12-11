package main

import (
	"testing"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func presenceEvent(chat string, fromMe bool, state types.ChatPresence, media types.ChatPresenceMedia) *events.ChatPresence {
	jid, _ := types.ParseJID(chat)
	return &events.ChatPresence{
		MessageSource: types.MessageSource{Chat: jid, Sender: jid, IsFromMe: fromMe},
		State:         state,
		Media:         media,
	}
}

func TestPresenceWatchListParsesAndSkipsJunk(t *testing.T) {
	t.Setenv("WEBHOOK_PRESENCE_JIDS", " 5585900000000@s.whatsapp.net, ,111@lid:3 ,123@lid")
	got := presenceWatchList()
	if len(got) < 2 || got[0].User != "5585900000000" {
		t.Fatalf("unexpected watch list: %v", got)
	}
}

func TestPresencePayloadForWatchedChat(t *testing.T) {
	t.Setenv("WEBHOOK_PRESENCE_JIDS", "123@lid")
	p := presencePayload(presenceWatchList(), presenceEvent("123@lid", false, types.ChatPresenceComposing, types.ChatPresenceMediaAudio))
	if p == nil || p.EventType != "presence" || p.Content != "composing" || p.MediaType != "audio" || p.ChatJID != "123@lid" {
		t.Fatalf("unexpected payload: %+v", p)
	}
}

func TestPresencePayloadIgnoresOthers(t *testing.T) {
	t.Setenv("WEBHOOK_PRESENCE_JIDS", "123@lid")
	watch := presenceWatchList()
	if presencePayload(watch, presenceEvent("999@lid", false, types.ChatPresenceComposing, "")) != nil {
		t.Fatal("unwatched chat must be ignored")
	}
	if presencePayload(watch, presenceEvent("123@lid", true, types.ChatPresenceComposing, "")) != nil {
		t.Fatal("own presence must be ignored")
	}
	if presencePayload(nil, presenceEvent("123@lid", false, types.ChatPresencePaused, "")) != nil {
		t.Fatal("empty watch list turns the feature off")
	}
}
