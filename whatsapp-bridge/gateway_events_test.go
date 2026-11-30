package main

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestGatewayKeyAddsPhoneForLidChats(t *testing.T) {
	lid := types.JID{User: "123", Server: types.HiddenUserServer}
	pn := types.JID{User: "5585999990000", Server: types.DefaultUserServer}
	info := types.MessageInfo{MessageSource: types.MessageSource{Chat: lid, Sender: lid, SenderAlt: pn}}
	info.ID = "ABC"
	key := gatewayKey(info)
	if key["remoteJid"] != lid.String() || key["remoteJidAlt"] != pn.String() || key["fromMe"] != false || key["id"] != "ABC" {
		t.Fatalf("bad key: %+v", key)
	}
	plain := types.MessageInfo{MessageSource: types.MessageSource{Chat: pn, Sender: pn}}
	if _, has := gatewayKey(plain)["remoteJidAlt"]; has {
		t.Fatal("phone chats must not carry remoteJidAlt")
	}
}

func TestGatewayMessageDataIsCamelCaseProtoJSON(t *testing.T) {
	info := types.MessageInfo{PushName: "Ana", Timestamp: time.Unix(1700000000, 0)}
	info.Chat = types.JID{User: "5585999990000", Server: types.DefaultUserServer}
	data, err := gatewayMessageData(info, &waProto.Message{Conversation: proto.String("oi")})
	if err != nil {
		t.Fatal(err)
	}
	msg := data["message"].(map[string]interface{})
	if msg["conversation"] != "oi" || data["pushName"] != "Ana" || data["messageTimestamp"] != int64(1700000000) {
		t.Fatalf("bad data: %+v", data)
	}
}

func TestGatewayRetryDelay(t *testing.T) {
	if gatewayRetryDelay(200, 1) != 0 || gatewayRetryDelay(400, 1) != 0 || gatewayRetryDelay(401, 1) != 0 {
		t.Fatal("2xx and 4xx must not retry")
	}
	if gatewayRetryDelay(503, 1) == 0 || gatewayRetryDelay(429, 2) == 0 || gatewayRetryDelay(0, 1) == 0 {
		t.Fatal("5xx, 429 and network failures must retry")
	}
	if gatewayRetryDelay(503, 4) != 0 {
		t.Fatal("must give up after 4 attempts")
	}
}

func TestPostGatewayEventSendsEnvelopeAndToken(t *testing.T) {
	var mu sync.Mutex
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = map[string]string{"token": r.Header.Get("X-Bridge-Token"), "ct": r.Header.Get("Content-Type")}
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer srv.Close()
	t.Setenv("GATEWAY_WEBHOOK_URL", srv.URL)
	t.Setenv("GATEWAY_INSTANCE", "loja1")
	old := webhookAuthToken
	webhookAuthToken = "tok"
	defer func() { webhookAuthToken = old }()
	postGatewayEvent(gatewayEvent{Event: "connection.update", Instance: "loja1", Data: map[string]interface{}{"state": "open"}})
	mu.Lock()
	defer mu.Unlock()
	if got["token"] != "tok" || got["ct"] != "application/json" {
		t.Fatalf("headers: %+v", got)
	}
}

func TestGatewayEventsDisabledWithoutEnv(t *testing.T) {
	t.Setenv("GATEWAY_WEBHOOK_URL", "")
	t.Setenv("GATEWAY_INSTANCE", "x")
	if gatewayEventsEnabled() {
		t.Fatal("must be off without a URL")
	}
}
