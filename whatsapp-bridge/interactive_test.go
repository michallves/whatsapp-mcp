package main

import (
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func TestDescribeInteractiveNativeFlow(t *testing.T) {
	msg := &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String("Escolha")},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
				{Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(`{"display_text":"Sim","id":"yes"}`)},
				{Name: proto.String("galaxy_message"), ButtonParamsJSON: proto.String(`{"flow_cta":"CLIQUE AQUI"}`)},
			}},
		},
	}}
	got := extractTextContent(msg)
	for _, want := range []string{"Escolha", "id=yes] Sim", "CLIQUE AQUI"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestFlowResponseOmitsParams(t *testing.T) {
	msg := &waE2E.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{
		Body: &waE2E.InteractiveResponseMessage_Body{Text: proto.String("Resposta enviada")},
		InteractiveResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage_{
			NativeFlowResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage{
				Name: proto.String("flow"), ParamsJSON: proto.String(`{"cpf":"123"}`)},
		},
	}}
	got := extractTextContent(msg)
	if !strings.Contains(got, "Resposta enviada") || strings.Contains(got, "123") {
		t.Errorf("unexpected %q", got)
	}
}

func TestBuildInteractiveReply(t *testing.T) {
	for _, k := range []string{"button", "list", "template", "native_flow"} {
		if m, err := buildInteractiveReply(InteractiveReplyRequest{Kind: k, OptionID: "x", Title: "T"}); err != nil || m == nil {
			t.Errorf("%s: %v", k, err)
		}
	}
	if _, err := buildInteractiveReply(InteractiveReplyRequest{Kind: "bogus", OptionID: "x"}); err == nil {
		t.Error("expected error")
	}
}

func TestDescribeFlowButtonShowsTokenAndData(t *testing.T) {
	params := `{"flow_cta":"CLIQUE AQUI","flow_id":"123","flow_token":"tok-1","mode":"published","flow_action":"navigate","flow_action_payload":{"screen":"ROTAS","data":{"rotas":[{"id":"r1","title":"Canindé → Fortaleza"}]}}}`
	msg := &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
				{Name: proto.String("galaxy_message"), ButtonParamsJSON: proto.String(params)},
			}},
		},
	}}
	got := extractTextContent(msg)
	for _, want := range []string{"flow_id=123", "flow_token=tok-1", "ação=navigate", "tela=ROTAS", `"id":"r1"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestBuildFlowReply(t *testing.T) {
	m, err := buildFlowReply(InteractiveReplyRequest{Kind: "flow", OptionID: "tok-1", ParamsJSON: `{"rota":"r1"}`, MessageID: "M1"})
	if err != nil {
		t.Fatal(err)
	}
	nf := m.GetInteractiveResponseMessage().GetNativeFlowResponseMessage()
	if nf.GetName() != "galaxy_message" || !strings.Contains(nf.GetParamsJSON(), `"flow_token":"tok-1"`) || !strings.Contains(nf.GetParamsJSON(), `"rota":"r1"`) {
		t.Errorf("unexpected %s %s", nf.GetName(), nf.GetParamsJSON())
	}
	if m.GetInteractiveResponseMessage().GetContextInfo().GetStanzaID() != "M1" {
		t.Error("missing quote")
	}
	if _, err := buildFlowReply(InteractiveReplyRequest{Kind: "flow", ParamsJSON: `{"rota":"r1"}`}); err == nil {
		t.Error("expected error without token")
	}
	if _, err := buildFlowReply(InteractiveReplyRequest{Kind: "flow", OptionID: "t", ParamsJSON: `[1]`}); err == nil {
		t.Error("expected error for non-object params")
	}
}
