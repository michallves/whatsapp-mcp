package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const mediaRetryTimeout = 45 * time.Second

var mediaRetryWaiters = struct {
	sync.Mutex
	byID map[string]chan *events.MediaRetry
}{byID: map[string]chan *events.MediaRetry{}}

func isExpiredMediaError(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

func registerMediaRetryWaiter(messageID string) (chan *events.MediaRetry, func()) {
	ch := make(chan *events.MediaRetry, 1)
	mediaRetryWaiters.Lock()
	mediaRetryWaiters.byID[messageID] = ch
	mediaRetryWaiters.Unlock()
	return ch, func() {
		mediaRetryWaiters.Lock()
		if mediaRetryWaiters.byID[messageID] == ch {
			delete(mediaRetryWaiters.byID, messageID)
		}
		mediaRetryWaiters.Unlock()
	}
}

func deliverMediaRetry(evt *events.MediaRetry) bool {
	mediaRetryWaiters.Lock()
	ch, ok := mediaRetryWaiters.byID[evt.MessageID]
	mediaRetryWaiters.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- evt:
	default:
	}
	return true
}

func mediaRetryDirectPath(evt *events.MediaRetry, mediaKey []byte) (string, error) {
	if evt.Error != nil {
		return "", fmt.Errorf("phone could not resend media (code %d)", evt.Error.Code)
	}
	notif, err := whatsmeow.DecryptMediaRetryNotification(evt, mediaKey)
	if err != nil {
		return "", err
	}
	if notif.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || notif.GetDirectPath() == "" {
		return "", fmt.Errorf("phone could not resend media (result %s)", notif.GetResult().String())
	}
	return notif.GetDirectPath(), nil
}

var sendMediaRetryReceipt = func(client *whatsmeow.Client, info *types.MessageInfo, mediaKey []byte) error {
	return client.SendMediaRetryReceipt(context.Background(), info, mediaKey)
}

// requestMediaFromPhone asks the paired phone to upload expired media again and
// returns the new direct path. Only direct chats are supported.
func requestMediaFromPhone(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string, mediaKey []byte) (string, error) {
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return "", err
	}
	var fromMe bool
	if err := messageStore.db.QueryRow("SELECT is_from_me FROM messages WHERE id = ? AND chat_jid = ?", messageID, chatJID).Scan(&fromMe); err != nil {
		return "", err
	}
	info := &types.MessageInfo{ID: messageID, MessageSource: types.MessageSource{Chat: chat, Sender: chat, IsFromMe: fromMe, IsGroup: chat.Server == types.GroupServer}}
	if info.IsGroup {
		return "", fmt.Errorf("media retry for groups needs the sender")
	}
	ch, done := registerMediaRetryWaiter(messageID)
	defer done()
	if err := sendMediaRetryReceipt(client, info, mediaKey); err != nil {
		return "", err
	}
	select {
	case evt := <-ch:
		return mediaRetryDirectPath(evt, mediaKey)
	case <-time.After(mediaRetryTimeout):
		return "", fmt.Errorf("phone did not answer the media retry in time")
	}
}
