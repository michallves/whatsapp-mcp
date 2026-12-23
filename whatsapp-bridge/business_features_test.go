package main

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func labelStore(t *testing.T) *MessageStore {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "labels.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := ensureLabelsSchema(db); err != nil {
		t.Fatal(err)
	}
	return &MessageStore{db: db}
}

func TestOrderDetailsKeepItemsAndUnits(t *testing.T) {
	got := orderDetailsOf(&types.OrderDetails{ID: "O1", Price: types.OrderPrice{Total: 45900, Currency: "BRL"},
		Products: []types.OrderProduct{{ID: "P1", Name: " Caneca ", Quantity: 2, Price: 22950, Currency: "BRL",
			VariantInfo: types.VariantInfo{Properties: "Cor: azul"}}}})
	want := orderDetailsData{ID: "O1", Total1000: 45900, Currency: "BRL", Items: []orderItemData{
		{ID: "P1", Name: "Caneca", Quantity: 2, Price1000: 22950, Currency: "BRL", Variant: "Cor: azul"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if text := describeOrderItems(got); text != "2x Caneca (BRL 22.95)" {
		t.Fatalf("items text %q", text)
	}
	empty, _ := json.Marshal(orderDetailsOf(&types.OrderDetails{}))
	if !strings.Contains(string(empty), `"items":[]`) {
		t.Fatalf("empty cart must send a list: %s", empty)
	}
}

func TestDescribeOrderIsReadable(t *testing.T) {
	msg := &waE2E.Message{OrderMessage: &waE2E.OrderMessage{ItemCount: proto.Int32(2),
		TotalAmount1000: proto.Int64(45900), TotalCurrencyCode: proto.String("BRL"), Message: proto.String("Entrega hoje?")}}
	if got := describeRichMessage(msg); got != "[Carrinho do catálogo] 2 item(ns), total BRL 45.90\nEntrega hoje?" {
		t.Fatalf("got %q", got)
	}
	if hasReadableOrder(msg) || hasReadableOrder(&waE2E.Message{}) {
		t.Fatal("a cart without id and token cannot be read")
	}
}

func TestMissedCallIgnoresCallsTakenElsewhere(t *testing.T) {
	cases := []struct {
		result, reason string
		want           bool
	}{
		{"missed", "", true}, {"missed", "timeout", true}, {"missed", "accepted_elsewhere", false},
		{"missed", "rejected_elsewhere", false}, {"ended", "", false}, {"rejected", "", false},
	}
	for _, c := range cases {
		if got := missedCall(c.result, c.reason); got != c.want {
			t.Errorf("missedCall(%q, %q)=%v", c.result, c.reason, got)
		}
	}
}

func TestMissedCallDataCarriesPhoneOfLIDCaller(t *testing.T) {
	got := missedCallData(types.BasicCallMeta{CallID: "C1", Timestamp: time.Unix(1797990000, 0),
		CallCreator:    types.JID{User: "123", Device: 4, Server: types.HiddenUserServer},
		CallCreatorAlt: types.JID{User: "5585999", Device: 4, Server: types.DefaultUserServer}}, "voice")
	key := got["key"].(map[string]interface{})
	if key["remoteJid"] != "123@lid" || key["remoteJidAlt"] != "5585999@s.whatsapp.net" || key["id"] != "C1" {
		t.Fatalf("key %+v", key)
	}
	if got["messageTimestamp"] != int64(1797990000) || got["callType"] != "voice" {
		t.Fatalf("data %+v", got)
	}
}

func TestReplyButtonsMessage(t *testing.T) {
	msg, nodes, err := buildReplyButtons(ButtonsSendRequest{Body: "Entrega ou retirada?",
		Buttons: []ReplyButton{{ID: "entrega", Text: "Entrega"}, {Text: "Retirada"}}})
	if err != nil {
		t.Fatal(err)
	}
	flow := msg.GetInteractiveMessage().GetNativeFlowMessage()
	if len(flow.GetButtons()) != 2 || flow.GetButtons()[0].GetName() != "quick_reply" {
		t.Fatalf("buttons %+v", flow.GetButtons())
	}
	if got := flow.GetButtons()[1].GetButtonParamsJSON(); got != `{"display_text":"Retirada","id":"b2"}` {
		t.Fatalf("params %s", got)
	}
	if nodes[0].Tag != "biz" {
		t.Fatalf("node %+v", nodes)
	}
}

func TestReplyButtonsRejectWhatTheAppWouldNotShow(t *testing.T) {
	bad := []ButtonsSendRequest{
		{Body: " ", Buttons: []ReplyButton{{Text: "Sim"}}},
		{Body: "x"},
		{Body: "x", Buttons: []ReplyButton{{Text: "1"}, {Text: "2"}, {Text: "3"}, {Text: "4"}, {Text: "5"}, {Text: "6"}, {Text: "7"}, {Text: "8"}, {Text: "9"}, {Text: "10"}, {Text: "11"}}},
		{Body: "x", Buttons: []ReplyButton{{Text: strings.Repeat("a", 21)}}},
		{Body: "x", Buttons: []ReplyButton{{Text: "Sim"}, {Text: "Sim"}}},
		{Body: "x", Buttons: []ReplyButton{{ID: "1", Text: "Sim"}, {ID: "1", Text: "Não"}}},
	}
	for i, req := range bad {
		if _, _, err := buildReplyButtons(req); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
	if _, _, err := buildReplyButtons(ButtonsSendRequest{Body: "x", Buttons: []ReplyButton{{Text: strings.Repeat("ã", 20)}}}); err != nil {
		t.Errorf("accents must count as one character: %v", err)
	}
}

func TestLabelsFollowTheEventsOfThePhone(t *testing.T) {
	store := labelStore(t)
	edit := func(id, name string, deleted bool) {
		handleLabelEvent(store, &events.LabelEdit{LabelID: id,
			Action: &waSyncAction.LabelEditAction{Name: proto.String(name), Color: proto.Int32(3), Deleted: proto.Bool(deleted)}})
	}
	edit("2", "Pago", false)
	edit("10", "Conversando", false)
	edit("3", "Velha", false)
	edit("3", "", true)
	labels, err := store.Labels()
	if err != nil {
		t.Fatal(err)
	}
	if want := []waLabel{{"2", "Pago", 3}, {"10", "Conversando", 3}}; !reflect.DeepEqual(labels, want) {
		t.Fatalf("labels %+v", labels)
	}
	if next, _ := store.nextLabelID(); next != "11" {
		t.Fatalf("next id %s", next)
	}
	chat := types.JID{User: "55", Server: types.DefaultUserServer}
	assoc := func(on bool) {
		handleLabelEvent(store, &events.LabelAssociationChat{JID: chat, LabelID: "2",
			Action: &waSyncAction.LabelAssociationAction{Labeled: proto.Bool(on)}})
	}
	assoc(true)
	if !store.chatHasLabel("2", chat.String()) {
		t.Fatal("label not stored")
	}
	assoc(false)
	if store.chatHasLabel("2", chat.String()) {
		t.Fatal("label not removed")
	}
}

func TestPlanChatLabelOnlyTouchesTheGivenLabels(t *testing.T) {
	labels := []waLabel{{ID: "1", Name: "Novo contato"}, {ID: "2", Name: "Conversando"}, {ID: "3", Name: "VIP"}}
	on := map[string]bool{"1": true, "3": true}
	has := func(id string) bool { return on[id] }
	plan := planChatLabel(labels, ChatLabelRequest{Name: "conversando", Remove: []string{"Novo contato", "Conversando", "Pronto"}}, has)
	if !reflect.DeepEqual(plan, labelPlan{add: "2", remove: []string{"1"}}) {
		t.Fatalf("plan %+v", plan)
	}
	if again := planChatLabel(labels, ChatLabelRequest{Name: "VIP"}, has); again.add != "" || again.create {
		t.Fatalf("label already there: %+v", again)
	}
	if created := planChatLabel(labels, ChatLabelRequest{Name: "Pronto"}, has); !created.create {
		t.Fatalf("missing label must be created: %+v", created)
	}
}
