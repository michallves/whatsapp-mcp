package main

// Gateway-format webhook (GATEWAY_WEBHOOK_URL).
//
// The classic webhook (WEBHOOK_URL) sends a flattened payload for assistants.
// A multi-business gateway needs the shape of the Evolution-style events:
//
//	{"event": "messages.upsert", "instance": "<name>", "data": {...}}
//
// where data.key / data.message follow the WhatsApp protobuf JSON (camelCase),
// the same shape the ALLAPP webhook already reads. Enabled only when
// GATEWAY_WEBHOOK_URL is set; GATEWAY_INSTANCE names the instance.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/encoding/protojson"
)

const gatewayMaxMediaBytes = 10 * 1024 * 1024

var gatewayHTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func gatewayWebhookURL() string   { return strings.TrimSpace(os.Getenv("GATEWAY_WEBHOOK_URL")) }
func gatewayInstanceName() string { return strings.TrimSpace(os.Getenv("GATEWAY_INSTANCE")) }

func gatewayEventsEnabled() bool { return gatewayWebhookURL() != "" && gatewayInstanceName() != "" }

type gatewayEvent struct {
	Event    string                 `json:"event"`
	Instance string                 `json:"instance"`
	Data     map[string]interface{} `json:"data"`
}

// gatewayRetryDelay returns the wait before retry `attempt` (1-based), or 0
// when the status is final (success or a client error that will not change).
func gatewayRetryDelay(status, attempt int) time.Duration {
	if status >= 200 && status < 300 {
		return 0
	}
	if status >= 400 && status < 500 && status != 408 && status != 429 {
		return 0
	}
	if attempt >= 4 {
		return 0
	}
	return time.Duration(attempt*attempt) * 2 * time.Second
}

func postGatewayEvent(ev gatewayEvent) {
	if !gatewayEventsEnabled() {
		return
	}
	body, err := json.Marshal(ev)
	if err != nil {
		fmt.Printf("gateway event %s: marshal failed: %v\n", ev.Event, err)
		return
	}
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequest(http.MethodPost, gatewayWebhookURL(), bytes.NewReader(body))
		if err != nil {
			fmt.Printf("gateway event %s: bad URL: %v\n", ev.Event, err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if webhookAuthToken != "" {
			req.Header.Set("X-Bridge-Token", webhookAuthToken)
		}
		status := 0
		if resp, err := gatewayHTTPClient.Do(req); err == nil {
			status = resp.StatusCode
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		wait := gatewayRetryDelay(status, attempt)
		if wait == 0 {
			if status < 200 || status >= 300 {
				fmt.Printf("gateway event %s dropped (status %d)\n", ev.Event, status)
			}
			return
		}
		time.Sleep(wait)
	}
}

func emitGatewayEvent(event string, data map[string]interface{}) {
	if !gatewayEventsEnabled() {
		return
	}
	go postGatewayEvent(gatewayEvent{Event: event, Instance: gatewayInstanceName(), Data: data})
}

// gatewayKey builds data.key. When the chat is a LID, the phone JID (when
// known) goes in remoteJidAlt so the receiver can resolve the number.
func gatewayKey(info types.MessageInfo) map[string]interface{} {
	key := map[string]interface{}{
		"remoteJid": info.Chat.String(),
		"fromMe":    info.IsFromMe,
		"id":        string(info.ID),
	}
	if info.IsGroup {
		key["participant"] = info.Sender.String()
	}
	alt := info.SenderAlt
	if info.IsFromMe {
		alt = info.RecipientAlt
	}
	if info.Chat.Server == types.HiddenUserServer && !alt.IsEmpty() {
		key["remoteJidAlt"] = alt.String()
	}
	return key
}

func downloadableOf(msg *waProto.Message) (whatsmeow.DownloadableMessage, int64) {
	switch {
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage(), int64(msg.GetImageMessage().GetFileLength())
	case msg.GetAudioMessage() != nil:
		return msg.GetAudioMessage(), int64(msg.GetAudioMessage().GetFileLength())
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage(), int64(msg.GetVideoMessage().GetFileLength())
	case msg.GetDocumentMessage() != nil:
		return msg.GetDocumentMessage(), int64(msg.GetDocumentMessage().GetFileLength())
	case msg.GetStickerMessage() != nil:
		return msg.GetStickerMessage(), int64(msg.GetStickerMessage().GetFileLength())
	}
	return nil, 0
}

// gatewayMessageData builds the data of a messages.upsert event.
func gatewayMessageData(info types.MessageInfo, msg *waProto.Message) (map[string]interface{}, error) {
	raw, err := protojson.MarshalOptions{UseProtoNames: false}.Marshal(msg)
	if err != nil {
		return nil, err
	}
	var message map[string]interface{}
	if err := json.Unmarshal(raw, &message); err != nil {
		return nil, err
	}
	data := map[string]interface{}{
		"key":              gatewayKey(info),
		"pushName":         info.PushName,
		"messageTimestamp": info.Timestamp.Unix(),
		"message":          message,
	}
	return data, nil
}

func emitGatewayMessage(client *whatsmeow.Client, v *events.Message) {
	if !gatewayEventsEnabled() || v.Message == nil {
		return
	}
	data, err := gatewayMessageData(v.Info, v.Message)
	if err != nil {
		fmt.Printf("gateway message %s: %v\n", v.Info.ID, err)
		return
	}
	go func() {
		if dl, size := downloadableOf(v.Message); dl != nil && size <= gatewayMaxMediaBytes {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if buf, err := client.Download(ctx, dl); err == nil {
				data["base64"] = base64.StdEncoding.EncodeToString(buf)
			} else {
				fmt.Printf("gateway media download %s failed: %v\n", v.Info.ID, err)
			}
		}
		attachOrderDetails(client, v, data)
		postGatewayEvent(gatewayEvent{Event: "messages.upsert", Instance: gatewayInstanceName(), Data: data})
	}()
}
