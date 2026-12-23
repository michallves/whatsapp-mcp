package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestEventResponseIsReadableByTheOtherSide(t *testing.T) {
	creator, responder := types.NewJID("111", types.HiddenUserServer), types.NewJID("222", types.HiddenUserServer)
	secret := bytes.Repeat([]byte{7}, 32)
	for _, chat := range []types.JID{types.NewJID("9", types.GroupServer), creator} {
		info := types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: creator, IsGroup: chat.Server == types.GroupServer}, ID: "P1"}
		msg, err := encryptEventResponse(info, responder, secret, &waE2E.EventResponseMessage{
			Response: waE2E.EventResponseMessage_MAYBE.Enum(), ExtraGuestCount: proto.Int32(2),
		})
		if err != nil {
			t.Fatal(err)
		}
		theirs := &whatsmeow.Client{Store: &store.Device{MsgSecrets: fakeSecrets{sender: creator}}}
		got, err := decryptEventResponse(context.Background(), theirs, &events.Message{
			Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: responder}}, Message: msg,
		})
		if err != nil {
			t.Fatal(err)
		}
		if eventResponseLabel(got.GetResponse()) != "maybe" || got.GetExtraGuestCount() != 2 {
			t.Fatalf("got %v", got)
		}
	}
}

func TestChatStatePatch(t *testing.T) {
	target := types.NewJID("1", types.HiddenUserServer)
	for action, mutations := range map[string]int{"archive": 2, "unarchive": 1, "pin": 1, "unpin": 1, "mute": 1, "unmute": 1} {
		patch, err := chatStatePatch(target, ChatStateRequest{Action: action, MuteHours: 8})
		if err != nil || len(patch.Mutations) != mutations {
			t.Errorf("%s: %d mutations, %v", action, len(patch.Mutations), err)
		}
	}
	for _, req := range []ChatStateRequest{{Action: "delete"}, {}, {Action: "mute", MuteHours: -1}} {
		if _, err := chatStatePatch(target, req); err == nil {
			t.Errorf("%+v must fail", req)
		}
	}
}

func TestCreatorWithoutServerTriesLIDAndPhone(t *testing.T) {
	group := types.NewJID("1", types.GroupServer)
	got, err := pollCreatorCandidates(PollVoteRequest{SenderJID: "77"}, group, types.EmptyJID, types.EmptyJID)
	if err != nil || len(got) != 2 || got[0].Server != types.HiddenUserServer || got[1].Server != types.DefaultUserServer {
		t.Fatalf("got %v %v", got, err)
	}
}

func TestAccountActionRefusals(t *testing.T) {
	mux := http.NewServeMux()
	registerAccountActionEndpoints(mux, func(h http.HandlerFunc) http.HandlerFunc { return h }, &whatsmeow.Client{Store: &store.Device{}}, newRichStore(t))
	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/api/respond-event", `{"recipient":"1@lid"}`, http.StatusBadRequest},
		{"/api/respond-event", `{"recipient":"1@lid","message_id":"E","response":"yes"}`, http.StatusBadRequest},
		{"/api/respond-event", `{"recipient":"1@lid","message_id":"E","response":"going","extra_guests":99}`, http.StatusBadRequest},
		{"/api/respond-event", `{"recipient":"1@lid","message_id":"E","response":"going"}`, http.StatusServiceUnavailable},
		{"/api/chat-state", `{"action":"pin"}`, http.StatusBadRequest},
		{"/api/chat-state", `{"recipient":"1@lid","action":"delete"}`, http.StatusBadRequest},
		{"/api/chat-state", `{"recipient":"1@lid","action":"pin"}`, http.StatusServiceUnavailable},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.body)))
		if w.Code != c.want {
			t.Errorf("%s %s: got %d want %d", c.path, c.body, w.Code, c.want)
		}
	}
}
