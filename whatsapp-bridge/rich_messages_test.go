package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	_ "github.com/mattn/go-sqlite3"
)

func TestBuildPixBRCodeMatchesCentralBankExample(t *testing.T) {
	got, err := buildPixBRCode("123e4567-e12b-12d1-a456-426655440000", "Fulano de Tal", "BRASILIA", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := "00020126580014br.gov.bcb.pix0136123e4567-e12b-12d1-a456-4266554400005204000053039865802BR5913Fulano de Tal6008BRASILIA62070503***63041D3D"
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

func TestBuildPixBRCodeWithAmountAndAccents(t *testing.T) {
	got, err := buildPixBRCode("loja@exemplo.com", "Loja São João Comércio de Roupas", "Fortaleza", "PED-123", 1990)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"540519.90", "5925Loja Sao Joao Comercio de", "6009Fortaleza", "0506PED123"} {
		if !strings.Contains(got, part) {
			t.Fatalf("%q missing in %s", part, got)
		}
	}
	body := got[:len(got)-4]
	if crc := got[len(got)-4:]; crc != strings.ToUpper(crc) || len(crc) != 4 || crc16Hex(body) != crc {
		t.Fatalf("bad crc in %s", got)
	}
}

func crc16Hex(s string) string {
	return fmt.Sprintf("%04X", crc16CCITT(s))
}

func TestBuildPixBRCodeNeedsCity(t *testing.T) {
	if _, err := buildPixBRCode("k", "Nome", "", "", 0); err == nil {
		t.Fatal("expected error without city")
	}
}

func TestValidatePix(t *testing.T) {
	req := PixSendRequest{Key: " 12345678900 ", KeyType: "cpf", MerchantName: "Maria"}
	keyType, err := validatePix(&req)
	if err != nil || keyType != "CPF" || req.Mode != "card" || req.Key != "12345678900" {
		t.Fatalf("got %q %v %+v", keyType, err, req)
	}
	bad := PixSendRequest{Key: "x", KeyType: "pix", MerchantName: "M"}
	if _, err := validatePix(&bad); err == nil {
		t.Fatal("expected invalid key type")
	}
	mode := PixSendRequest{Key: "x", KeyType: "evp", MerchantName: "M", Mode: "qr"}
	if _, err := validatePix(&mode); err == nil {
		t.Fatal("expected invalid mode")
	}
}

func TestPixCardCarriesStaticKey(t *testing.T) {
	msg, nodes := buildPixCard(PixSendRequest{Key: "a@b.com", MerchantName: "Loja", AmountCents: 123456, Description: "Pedido 7"}, "EMAIL")
	buttons := msg.GetInteractiveMessage().GetNativeFlowMessage().GetButtons()
	if len(buttons) != 1 || buttons[0].GetName() != "payment_info" || len(nodes) != 1 || nodes[0].Tag != "biz" {
		t.Fatalf("unexpected card %v %v", buttons, nodes)
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(buttons[0].GetButtonParamsJSON()), &params); err != nil {
		t.Fatal(err)
	}
	settings := params["payment_settings"].([]any)[0].(map[string]any)["pix_static_code"].(map[string]any)
	if settings["key"] != "a@b.com" || settings["key_type"] != "EMAIL" || settings["merchant_name"] != "Loja" {
		t.Fatalf("bad settings %v", settings)
	}
	if !strings.Contains(msg.GetInteractiveMessage().GetBody().GetText(), "R$ 1.234,56") {
		t.Fatalf("body without amount: %s", msg.GetInteractiveMessage().GetBody().GetText())
	}
}

func TestFormatBRL(t *testing.T) {
	for cents, want := range map[int64]string{5: "R$ 0,05", 1990: "R$ 19,90", 123456789: "R$ 1.234.567,89"} {
		if got := formatBRL(cents); got != want {
			t.Fatalf("%d: got %s want %s", cents, got, want)
		}
	}
}

func TestCleanOptions(t *testing.T) {
	if _, err := cleanOptions([]string{"a"}); err == nil {
		t.Fatal("one option must fail")
	}
	if _, err := cleanOptions([]string{"a", "a"}); err == nil {
		t.Fatal("duplicates must fail")
	}
	got, err := cleanOptions([]string{" a ", "", "b"})
	if err != nil || len(got) != 2 || got[0] != "a" {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestBuildVCard(t *testing.T) {
	card, err := buildVCard(ContactCard{Name: "Ana; Silva", Phone: "+55 (85) 99999-0000", Organization: "Loja"})
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"FN:Ana\\; Silva", "waid=5585999990000:+5585999990000", "ORG:Loja", "BEGIN:VCARD", "END:VCARD"} {
		if !strings.Contains(card, part) {
			t.Fatalf("%q missing in %s", part, card)
		}
	}
	if _, err := buildVCard(ContactCard{Name: "X", Phone: "12"}); err == nil {
		t.Fatal("short phone must fail")
	}
}

func TestBuildContactsSingleAndMany(t *testing.T) {
	one, _, err := buildContacts(ContactsSendRequest{Contacts: []ContactCard{{Name: "A", Phone: "5585999990000"}}})
	if err != nil || one.GetContactMessage() == nil {
		t.Fatalf("single: %v", err)
	}
	many, content, err := buildContacts(ContactsSendRequest{Contacts: []ContactCard{{Name: "A", Phone: "5585999990000"}, {Name: "B", Phone: "5585999990001"}}})
	if err != nil || len(many.GetContactsArrayMessage().GetContacts()) != 2 || content != "[Contato] A, B" {
		t.Fatalf("many: %v %s", err, content)
	}
}

func TestBuildEvent(t *testing.T) {
	if _, err := buildEvent(EventSendRequest{Name: "x"}); err == nil {
		t.Fatal("missing start must fail")
	}
	if _, err := buildEvent(EventSendRequest{Name: "x", StartTime: 10, EndTime: 5}); err == nil {
		t.Fatal("end before start must fail")
	}
	msg, err := buildEvent(EventSendRequest{Name: "Reunião", StartTime: 1765000000, LocationName: "Loja", JoinLink: "https://call"})
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.GetMessageContextInfo().GetMessageSecret()) != 32 {
		t.Fatal("event needs a message secret for responses")
	}
	text := describeEvent(msg.GetEventMessage())
	if !strings.Contains(text, "[Evento] Reunião") || !strings.Contains(text, "Onde: Loja") {
		t.Fatalf("bad description %s", text)
	}
}

func TestStickerArgs(t *testing.T) {
	static := strings.Join(stickerFFmpegArgs("in.png", "out.webp", false, 80), " ")
	if !strings.Contains(static, "-frames:v 1") || !strings.Contains(static, "libwebp") {
		t.Fatalf("static args %s", static)
	}
	animated := strings.Join(stickerFFmpegArgs("in.gif", "out.webp", true, 60), " ")
	if !strings.Contains(animated, "-loop 0") || !isAnimatedSource("a.MP4") || isAnimatedSource("a.png") {
		t.Fatalf("animated args %s", animated)
	}
}

func newRichStore(t *testing.T) *MessageStore {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if err := ensureRichMessageSchema(db); err != nil {
		t.Fatal(err)
	}
	return &MessageStore{db: db}
}

func TestPollVotesTally(t *testing.T) {
	store := newRichStore(t)
	poll := &waE2E.PollCreationMessage{Name: proto.String("Qual dia?"), SelectableOptionsCount: proto.Uint32(0)}
	for _, n := range []string{"Seg", "Ter", "Qua"} {
		poll.Options = append(poll.Options, &waE2E.PollCreationMessage_Option{OptionName: proto.String(n)})
	}
	if err := store.SavePoll("P1", "123@g.us", "me", poll, time.Now()); err != nil {
		t.Fatal(err)
	}
	hash := func(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }
	opts, _ := store.pollOptions("P1")
	t0 := time.Now()
	_ = store.SavePollVote("P1", "111", matchPollHashes(opts, [][]byte{hash("Seg"), hash("Qua")}), t0)
	_ = store.SavePollVote("P1", "222", matchPollHashes(opts, [][]byte{hash("Seg")}), t0)
	_ = store.SavePollVote("P1", "222", matchPollHashes(opts, [][]byte{hash("Ter")}), t0.Add(time.Second))
	_ = store.SavePollVote("P1", "222", matchPollHashes(opts, [][]byte{hash("Qua")}), t0.Add(-time.Second))
	_ = store.SavePollVote("P1", "333", matchPollHashes(opts, nil), t0)
	res, err := store.PollResults("P1")
	if err != nil {
		t.Fatal(err)
	}
	if res.TotalVoters != 2 || res.Options[0].Votes != 1 || res.Options[1].Votes != 1 || res.Options[2].Votes != 1 {
		t.Fatalf("bad tally %+v", res)
	}
	if _, err := store.PollResults("nope"); err == nil {
		t.Fatal("unknown poll must fail")
	}
}

func TestEventResponsesGrouped(t *testing.T) {
	store := newRichStore(t)
	ev := &waE2E.EventMessage{Name: proto.String("Festa"), StartTime: proto.Int64(100)}
	if err := store.SaveEvent("E1", "123@g.us", "me", ev, time.Now()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = store.SaveEventResponse("E1", "111", "going", 2, now)
	_ = store.SaveEventResponse("E1", "222", "maybe", 0, now)
	_ = store.SaveEventResponse("E1", "222", "not_going", 0, now.Add(time.Second))
	res, err := store.EventResponses("E1")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Responses["going"]) != 1 || res.ExtraGuests != 2 || len(res.Responses["not_going"]) != 1 || len(res.Responses["maybe"]) != 0 {
		t.Fatalf("bad responses %+v", res)
	}
}

func TestDescribeRichMessage(t *testing.T) {
	msg := &waE2E.Message{PollCreationMessageV3: &waE2E.PollCreationMessage{
		Name:                   proto.String("Cor?"),
		SelectableOptionsCount: proto.Uint32(1),
		Options:                []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("Azul")}, {OptionName: proto.String("Verde")}},
	}}
	if got := extractTextContent(msg); got != "[Enquete, escolha única] Cor?\n1. Azul\n2. Verde" {
		t.Fatalf("got %q", got)
	}
}

func TestBuildPollVariants(t *testing.T) {
	single, err := buildPoll(nil, PollSendRequest{Name: "Q", Options: []string{"A", "B"}, SelectableCount: 1})
	if err != nil || single.GetPollCreationMessage().GetSelectableOptionsCount() != 1 || len(single.GetMessageContextInfo().GetMessageSecret()) != 32 {
		t.Fatalf("single choice poll with a secret expected: %v", err)
	}
	multi, _ := buildPoll(nil, PollSendRequest{Name: "Q", Options: []string{"A", "B"}})
	if multi.GetPollCreationMessage() == nil {
		t.Fatal("multiple choice should use V1")
	}
	end := time.Now().Add(time.Hour).Unix()
	rich, _ := buildPoll(nil, PollSendRequest{Name: "Q", Options: []string{"A", "B"}, SelectableCount: 1, HideVoterNames: true, EndTime: end, AllowAddOption: true})
	p := rich.GetPollCreationMessage()
	if p == nil || !p.GetHideParticipantName() || p.GetEndTime() != end || !p.GetAllowAddOption() {
		t.Fatalf("rich poll fields missing: %v", p)
	}
	if !strings.Contains(describePoll(p), "votos anônimos") {
		t.Fatalf("description: %s", describePoll(p))
	}
	if _, err := buildPoll(nil, PollSendRequest{Name: "Q", Options: []string{"A", "B"}, EndTime: 10}); err == nil {
		t.Fatal("past end_time must fail")
	}
	if _, err := buildPoll(nil, PollSendRequest{Name: "Q", Options: []string{"A", "B"}, SelectableCount: 3}); err == nil {
		t.Fatal("selectable above options must fail")
	}
}

func TestAddPollOption(t *testing.T) {
	store := newRichStore(t)
	poll := &waE2E.PollCreationMessage{Name: proto.String("Q"), Options: []*waE2E.PollCreationMessage_Option{{OptionName: proto.String("A")}, {OptionName: proto.String("B")}}}
	_ = store.SavePoll("P2", "1@g.us", "me", poll, time.Now())
	_ = store.AddPollOption("P2", "C")
	_ = store.AddPollOption("P2", "A")
	opts, _ := store.pollOptions("P2")
	if strings.Join(opts, ",") != "A,B,C" {
		t.Fatalf("got %v", opts)
	}
}

func TestEventReminderAndCall(t *testing.T) {
	msg, err := buildEvent(EventSendRequest{Name: "Call", StartTime: 100, ScheduleCall: true, ReminderMinutes: 15, ExtraGuestsAllowed: true})
	if err != nil {
		t.Fatal(err)
	}
	ev := msg.GetEventMessage()
	if !ev.GetIsScheduleCall() || !ev.GetHasReminder() || ev.GetReminderOffsetSec() != 900 || !ev.GetExtraGuestsAllowed() {
		t.Fatalf("bad event %v", ev)
	}
	if _, err := buildEvent(EventSendRequest{Name: "x", StartTime: 1, ReminderMinutes: -1}); err == nil {
		t.Fatal("negative reminder must fail")
	}
}

func TestEventExternalLinkGoesToDescription(t *testing.T) {
	msg, err := buildEvent(EventSendRequest{Name: "Reunião", StartTime: 100, Description: "Pauta", JoinLink: "https://meet.google.com/abc-defg-hij"})
	if err != nil {
		t.Fatal(err)
	}
	ev := msg.GetEventMessage()
	if ev.GetJoinLink() != "" || ev.GetDescription() != "Pauta\n\nhttps://meet.google.com/abc-defg-hij" {
		t.Fatalf("got link %q description %q", ev.GetJoinLink(), ev.GetDescription())
	}
	wa, _ := buildEvent(EventSendRequest{Name: "Call", StartTime: 100, JoinLink: "https://call.whatsapp.com/video/TOKEN"})
	if wa.GetEventMessage().GetJoinLink() != "https://call.whatsapp.com/video/TOKEN" {
		t.Fatal("whatsapp call link must stay in joinLink")
	}
}

func TestDescribeReceivedLocation(t *testing.T) {
	pin := &waE2E.Message{LocationMessage: &waE2E.LocationMessage{
		DegreesLatitude: proto.Float64(-4.97012), DegreesLongitude: proto.Float64(-39.01571),
		Name: proto.String("Praça"), Address: proto.String("Rua A, 10"),
	}}
	if got := extractTextContent(pin); got != "[Localização: -4.970120,-39.015710] Praça, Rua A, 10" {
		t.Fatalf("pin = %q", got)
	}
	live := &waE2E.Message{LiveLocationMessage: &waE2E.LiveLocationMessage{
		DegreesLatitude: proto.Float64(1), DegreesLongitude: proto.Float64(2),
	}}
	if got := extractTextContent(live); got != "[Localização: 1.000000,2.000000]" {
		t.Fatalf("live = %q", got)
	}
}
