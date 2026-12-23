package main

// Which button someone tapped. Clients answer in different shapes: a buttons response,
// a template reply (it also tells the carousel card) or a native-flow response.

import (
	"encoding/json"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

type buttonReply struct {
	Kind      string
	ID        string
	Text      string
	CardIndex *uint32
	Context   *waE2E.ContextInfo
}

func buttonReplyOf(msg *waE2E.Message) *buttonReply {
	if r := msg.GetButtonsResponseMessage(); r != nil {
		return &buttonReply{Kind: "buttons", ID: r.GetSelectedButtonID(), Text: r.GetSelectedDisplayText(), Context: r.GetContextInfo()}
	}
	if r := msg.GetTemplateButtonReplyMessage(); r != nil {
		return &buttonReply{Kind: "template", ID: r.GetSelectedID(), Text: r.GetSelectedDisplayText(),
			CardIndex: r.SelectedCarouselCardIndex, Context: r.GetContextInfo()}
	}
	r := msg.GetInteractiveResponseMessage()
	n := r.GetNativeFlowResponseMessage()
	if n == nil {
		return nil
	}
	var params struct {
		ID string `json:"id"`
	}
	if json.Unmarshal([]byte(n.GetParamsJSON()), &params) != nil || strings.TrimSpace(params.ID) == "" {
		return nil
	}
	return &buttonReply{Kind: "native_flow", ID: params.ID, Text: r.GetBody().GetText(), Context: r.GetContextInfo()}
}

func (store *MessageStore) setButtonID(messageID, chatJID, buttonID string) error {
	_, err := store.db.Exec(`UPDATE messages SET button_id = ? WHERE id = ? AND chat_jid = ?`, buttonID, messageID, chatJID)
	return err
}
