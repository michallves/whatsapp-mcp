package main

import (
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestReceiptGatewayStatus(t *testing.T) {
	cases := map[types.ReceiptType]string{
		types.ReceiptTypeDelivered: "DELIVERY_ACK",
		types.ReceiptTypeRead:      "READ",
		types.ReceiptTypePlayed:    "PLAYED",
		types.ReceiptTypeReadSelf:  "",
		types.ReceiptTypeRetry:     "",
	}
	for in, want := range cases {
		if got := receiptGatewayStatus(in); got != want {
			t.Errorf("receiptGatewayStatus(%q)=%q want %q", in, got, want)
		}
	}
}

func TestPresenceGatewayName(t *testing.T) {
	if presenceGatewayName(types.ChatPresencePaused, "") != "paused" {
		t.Error("paused")
	}
	if presenceGatewayName(types.ChatPresenceComposing, types.ChatPresenceMediaAudio) != "recording" {
		t.Error("recording")
	}
	if presenceGatewayName(types.ChatPresenceComposing, types.ChatPresenceMediaText) != "composing" {
		t.Error("composing")
	}
}

func TestContactsParts(t *testing.T) {
	mk := func(n int) []map[string]interface{} {
		out := make([]map[string]interface{}, n)
		for i := range out {
			out[i] = map[string]interface{}{}
		}
		return out
	}
	if p := contactsParts(nil, 500); len(p) != 1 || len(p[0]) != 0 {
		t.Errorf("empty book: %v", p)
	}
	p := contactsParts(mk(1201), 500)
	if len(p) != 3 || len(p[0]) != 500 || len(p[2]) != 201 {
		t.Errorf("parts: %d", len(p))
	}
	if len(contactsParts(mk(500), 500)) != 1 {
		t.Error("exact fit is one part")
	}
}

func TestPollVoteGatewayData(t *testing.T) {
	info := types.MessageInfo{
		MessageSource: types.MessageSource{
			Chat:      types.NewJID("120363012345678901", types.GroupServer),
			Sender:    types.NewJID("123456789", types.HiddenUserServer),
			SenderAlt: types.NewJID("5585999990000", types.DefaultUserServer),
			IsGroup:   true,
		},
		ID: "VOTE1",
	}
	data := pollVoteGatewayData(info, "POLL1", []string{"Sim"})
	if data["pollMessageId"] != "POLL1" || data["voter"] != "123456789@lid" || data["voterAlt"] != "5585999990000@s.whatsapp.net" {
		t.Fatalf("unexpected data %v", data)
	}
	key := data["key"].(map[string]interface{})
	if key["remoteJid"] != "120363012345678901@g.us" || key["participant"] != "123456789@lid" {
		t.Fatalf("unexpected key %v", key)
	}
	if opts := data["options"].([]string); len(opts) != 1 || opts[0] != "Sim" {
		t.Fatalf("unexpected options %v", opts)
	}
}
