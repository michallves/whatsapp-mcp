package main

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow"
	waLog "go.mau.fi/whatsmeow/util/log"
)

func requestPairingCode(ctx context.Context, client *whatsmeow.Client, phone string, logger waLog.Logger) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(2 * time.Second):
	}
	code, err := client.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		logger.Errorf("Pairing code request failed: %v", err)
		return
	}
	logger.Infof("PAIRING CODE: %s", code)
}
