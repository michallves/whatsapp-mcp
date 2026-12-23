package main

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestButtonReplyKeepsTheIDInEveryShape(t *testing.T) {
	ctx := &waE2E.ContextInfo{StanzaID: proto.String("CARDS")}
	shapes := map[string]*waE2E.Message{
		"buttons": {ButtonsResponseMessage: &waE2E.ButtonsResponseMessage{SelectedButtonID: proto.String("item:a"), ContextInfo: ctx,
			Response: &waE2E.ButtonsResponseMessage_SelectedDisplayText{SelectedDisplayText: "Eu quero esse"}}},
		"template": {TemplateButtonReplyMessage: &waE2E.TemplateButtonReplyMessage{SelectedID: proto.String("item:a"),
			SelectedDisplayText: proto.String("Eu quero esse"), SelectedCarouselCardIndex: proto.Uint32(1), ContextInfo: ctx}},
		"native_flow": {InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{ContextInfo: ctx,
			Body: &waE2E.InteractiveResponseMessage_Body{Text: proto.String("Eu quero esse")},
			InteractiveResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage_{
				NativeFlowResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage{
					Name: proto.String("quick_reply"), ParamsJSON: proto.String(`{"id":"item:a"}`)}}}},
	}
	for kind, msg := range shapes {
		reply := buttonReplyOf(msg)
		if reply == nil || reply.Kind != kind || reply.ID != "item:a" || reply.Text != "Eu quero esse" {
			t.Errorf("%s: %+v", kind, reply)
		}
		if quoted, _, _ := extractQuotedMessageInfo(msg); quoted != "CARDS" {
			t.Errorf("%s lost the message it answers: %q", kind, quoted)
		}
		if got := extractTextContent(msg); got != "Eu quero esse" {
			t.Errorf("%s text %q", kind, got)
		}
	}
}

func TestOtherMessagesAreNotButtonReplies(t *testing.T) {
	flow := &waE2E.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{
		InteractiveResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage_{
			NativeFlowResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage{
				Name: proto.String("flow"), ParamsJSON: proto.String(`{"answer":"x"}`)}}}}
	for _, msg := range []*waE2E.Message{nil, {Conversation: proto.String("Pix")}, flow} {
		if reply := buttonReplyOf(msg); reply != nil {
			t.Errorf("unexpected %+v", reply)
		}
	}
}
