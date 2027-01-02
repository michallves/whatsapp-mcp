package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/util/random"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"go.mau.fi/whatsmeow/util/gcmutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	maxPollOptions    = 12
	stickerSide       = 512
	maxStickerSeconds = 6
)

type PollSendRequest struct {
	Recipient       string   `json:"recipient"`
	Name            string   `json:"name"`
	Options         []string `json:"options"`
	SelectableCount int      `json:"selectable_count"`
	HideVoterNames  bool     `json:"hide_voter_names,omitempty"`
	EndTime         int64    `json:"end_time,omitempty"`
	AllowAddOption  bool     `json:"allow_add_option,omitempty"`
}

type ContactCard struct {
	Name         string `json:"name"`
	Phone        string `json:"phone"`
	Organization string `json:"organization,omitempty"`
	Email        string `json:"email,omitempty"`
}

type ContactsSendRequest struct {
	Recipient string        `json:"recipient"`
	Contacts  []ContactCard `json:"contacts"`
}

type StickerSendRequest struct {
	Recipient string `json:"recipient"`
	MediaPath string `json:"media_path"`
}

type EventSendRequest struct {
	Recipient          string  `json:"recipient"`
	Name               string  `json:"name"`
	Description        string  `json:"description,omitempty"`
	StartTime          int64   `json:"start_time"`
	EndTime            int64   `json:"end_time,omitempty"`
	LocationName       string  `json:"location_name,omitempty"`
	LocationAddress    string  `json:"location_address,omitempty"`
	Latitude           float64 `json:"latitude,omitempty"`
	Longitude          float64 `json:"longitude,omitempty"`
	JoinLink           string  `json:"join_link,omitempty"`
	ExtraGuestsAllowed bool    `json:"extra_guests_allowed,omitempty"`
	CallType           string  `json:"call_type,omitempty"`
	ScheduleCall       bool    `json:"schedule_call,omitempty"`
	ReminderMinutes    int64   `json:"reminder_minutes,omitempty"`
	Canceled           bool    `json:"canceled,omitempty"`
}

type PixSendRequest struct {
	Recipient    string `json:"recipient"`
	Key          string `json:"key"`
	KeyType      string `json:"key_type"`
	MerchantName string `json:"merchant_name"`
	AmountCents  int64  `json:"amount_cents,omitempty"`
	Description  string `json:"description,omitempty"`
	City         string `json:"city,omitempty"`
	TxID         string `json:"txid,omitempty"`
	Mode         string `json:"mode,omitempty"`
}

type richSendResult struct {
	Success bool     `json:"success"`
	Message string   `json:"message"`
	ID      string   `json:"id,omitempty"`
	IDs     []string `json:"ids,omitempty"`
	BRCode  string   `json:"br_code,omitempty"`
}

func ensureRichMessageSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS polls (
			message_id TEXT PRIMARY KEY,
			chat_jid TEXT NOT NULL,
			creator TEXT,
			name TEXT NOT NULL,
			options TEXT NOT NULL,
			selectable_count INTEGER NOT NULL DEFAULT 0,
			hide_voter_names INTEGER NOT NULL DEFAULT 0,
			end_time INTEGER NOT NULL DEFAULT 0,
			allow_add_option INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP
		);
		CREATE TABLE IF NOT EXISTS poll_votes (
			poll_id TEXT NOT NULL,
			voter TEXT NOT NULL,
			options TEXT NOT NULL,
			updated_at TIMESTAMP,
			PRIMARY KEY (poll_id, voter)
		);
		CREATE TABLE IF NOT EXISTS wa_events (
			message_id TEXT PRIMARY KEY,
			chat_jid TEXT NOT NULL,
			creator TEXT,
			name TEXT NOT NULL,
			description TEXT,
			start_time INTEGER,
			end_time INTEGER,
			location TEXT,
			join_link TEXT,
			canceled INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP
		);
		CREATE TABLE IF NOT EXISTS wa_event_responses (
			event_id TEXT NOT NULL,
			responder TEXT NOT NULL,
			response TEXT NOT NULL,
			extra_guests INTEGER NOT NULL DEFAULT 0,
			updated_at TIMESTAMP,
			PRIMARY KEY (event_id, responder)
		);
	`)
	return err
}

func pollFromMessage(msg *waE2E.Message) *waE2E.PollCreationMessage {
	if msg == nil {
		return nil
	}
	for _, p := range []*waE2E.PollCreationMessage{
		msg.GetPollCreationMessage(), msg.GetPollCreationMessageV2(), msg.GetPollCreationMessageV3(),
		msg.GetPollCreationMessageV5(), msg.GetPollCreationMessageV6(),
	} {
		if p != nil {
			return p
		}
	}
	return nil
}

func pollOptionNames(poll *waE2E.PollCreationMessage) []string {
	names := make([]string, 0, len(poll.GetOptions()))
	for _, o := range poll.GetOptions() {
		names = append(names, o.GetOptionName())
	}
	return names
}

func describePoll(poll *waE2E.PollCreationMessage) string {
	kind := "escolha única"
	if poll.GetSelectableOptionsCount() != 1 {
		kind = "várias escolhas"
	}
	extras := []string{kind}
	if poll.GetHideParticipantName() {
		extras = append(extras, "votos anônimos")
	}
	if poll.GetAllowAddOption() {
		extras = append(extras, "todos podem adicionar opções")
	}
	if poll.GetEndTime() > 0 {
		extras = append(extras, "encerra "+time.Unix(poll.GetEndTime(), 0).Format("02/01/2006 15:04 MST"))
	}
	lines := []string{fmt.Sprintf("[Enquete, %s] %s", strings.Join(extras, ", "), poll.GetName())}
	for i, name := range pollOptionNames(poll) {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, name))
	}
	return strings.Join(lines, "\n")
}

func describeEvent(ev *waE2E.EventMessage) string {
	head := "[Evento] "
	if ev.GetIsCanceled() {
		head = "[Evento cancelado] "
	}
	lines := []string{head + ev.GetName()}
	if ev.GetStartTime() > 0 {
		when := time.Unix(ev.GetStartTime(), 0).Format("02/01/2006 15:04 MST")
		if ev.GetEndTime() > 0 {
			when += " até " + time.Unix(ev.GetEndTime(), 0).Format("02/01/2006 15:04 MST")
		}
		lines = append(lines, "Quando: "+when)
	}
	if loc := eventLocationText(ev.GetLocation()); loc != "" {
		lines = append(lines, "Onde: "+loc)
	}
	if ev.GetJoinLink() != "" {
		lines = append(lines, "Link da chamada: "+ev.GetJoinLink())
	}
	if ev.GetHasReminder() {
		lines = append(lines, fmt.Sprintf("Lembrete: %d min antes", ev.GetReminderOffsetSec()/60))
	}
	if ev.GetExtraGuestsAllowed() {
		lines = append(lines, "Aceita acompanhantes")
	}
	if d := strings.TrimSpace(ev.GetDescription()); d != "" {
		lines = append(lines, d)
	}
	return strings.Join(lines, "\n")
}

func eventLocationText(loc *waE2E.LocationMessage) string {
	if loc == nil {
		return ""
	}
	parts := []string{}
	for _, s := range []string{loc.GetName(), loc.GetAddress()} {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ", ")
}

func describeRichMessage(msg *waE2E.Message) string {
	if poll := pollFromMessage(msg); poll != nil {
		return describePoll(poll)
	}
	if ev := msg.GetEventMessage(); ev != nil {
		return describeEvent(ev)
	}
	if order := msg.GetOrderMessage(); order != nil {
		return describeOrder(order)
	}
	if loc := msg.GetLocationMessage(); loc != nil {
		return describeLocation(loc.GetDegreesLatitude(), loc.GetDegreesLongitude(), loc.GetName(), loc.GetAddress())
	}
	if live := msg.GetLiveLocationMessage(); live != nil {
		return describeLocation(live.GetDegreesLatitude(), live.GetDegreesLongitude(), live.GetCaption(), "")
	}
	return ""
}

// describeLocation renders a received pin as "[Localização: lat,lng] name, address".
func describeLocation(lat, lng float64, name, address string) string {
	text := fmt.Sprintf("[Localização: %.6f,%.6f]", lat, lng)
	var place []string
	for _, part := range []string{name, address} {
		if part = strings.TrimSpace(part); part != "" {
			place = append(place, part)
		}
	}
	if len(place) == 0 {
		return text
	}
	return text + " " + strings.Join(place, ", ")
}

func (store *MessageStore) SavePoll(id, chatJID, creator string, poll *waE2E.PollCreationMessage, at time.Time) error {
	options, _ := json.Marshal(pollOptionNames(poll))
	_, err := store.db.Exec(`INSERT OR REPLACE INTO polls (message_id, chat_jid, creator, name, options, selectable_count, hide_voter_names, end_time, allow_add_option, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, creator, poll.GetName(), string(options), poll.GetSelectableOptionsCount(), poll.GetHideParticipantName(), poll.GetEndTime(), poll.GetAllowAddOption(), at)
	return err
}

func (store *MessageStore) AddPollOption(pollID, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	options, err := store.pollOptions(pollID)
	if err != nil {
		return err
	}
	for _, o := range options {
		if o == name {
			return nil
		}
	}
	raw, _ := json.Marshal(append(options, name))
	_, err = store.db.Exec(`UPDATE polls SET options = ? WHERE message_id = ?`, string(raw), pollID)
	return err
}

func (store *MessageStore) SaveEvent(id, chatJID, creator string, ev *waE2E.EventMessage, at time.Time) error {
	_, err := store.db.Exec(`INSERT OR REPLACE INTO wa_events (message_id, chat_jid, creator, name, description, start_time, end_time, location, join_link, canceled, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, creator, ev.GetName(), ev.GetDescription(), ev.GetStartTime(), ev.GetEndTime(), eventLocationText(ev.GetLocation()), ev.GetJoinLink(), ev.GetIsCanceled(), at)
	return err
}

func (store *MessageStore) pollOptions(pollID string) ([]string, error) {
	var raw string
	if err := store.db.QueryRow(`SELECT options FROM polls WHERE message_id = ?`, pollID).Scan(&raw); err != nil {
		return nil, err
	}
	var names []string
	err := json.Unmarshal([]byte(raw), &names)
	return names, err
}

func matchPollHashes(options []string, hashes [][]byte) []string {
	chosen := []string{}
	for _, h := range hashes {
		for _, name := range options {
			sum := sha256.Sum256([]byte(name))
			if bytes.Equal(sum[:], h) {
				chosen = append(chosen, name)
				break
			}
		}
	}
	return chosen
}

func (store *MessageStore) SavePollVote(pollID, voter string, chosen []string, at time.Time) error {
	raw, _ := json.Marshal(chosen)
	_, err := store.db.Exec(`INSERT INTO poll_votes (poll_id, voter, options, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(poll_id, voter) DO UPDATE SET options = excluded.options, updated_at = excluded.updated_at
		WHERE excluded.updated_at >= poll_votes.updated_at`, pollID, voter, string(raw), at)
	return err
}

func (store *MessageStore) SaveEventResponse(eventID, responder, response string, extraGuests int32, at time.Time) error {
	_, err := store.db.Exec(`INSERT INTO wa_event_responses (event_id, responder, response, extra_guests, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(event_id, responder) DO UPDATE SET response = excluded.response, extra_guests = excluded.extra_guests, updated_at = excluded.updated_at
		WHERE excluded.updated_at >= wa_event_responses.updated_at`, eventID, responder, response, extraGuests, at)
	return err
}

func eventResponseLabel(t waE2E.EventResponseMessage_EventResponseType) string {
	switch t {
	case waE2E.EventResponseMessage_GOING:
		return "going"
	case waE2E.EventResponseMessage_NOT_GOING:
		return "not_going"
	case waE2E.EventResponseMessage_MAYBE:
		return "maybe"
	}
	return "unknown"
}

func origSenderFromKey(info types.MessageInfo, key *waCommon.MessageKey) (types.JID, error) {
	if key.GetFromMe() {
		return info.Sender, nil
	}
	if info.Chat.Server == types.DefaultUserServer || info.Chat.Server == types.HiddenUserServer {
		return types.ParseJID(key.GetRemoteJID())
	}
	return types.ParseJID(key.GetParticipant())
}

func eventResponseKey(responder types.JID, eventID string, creator types.JID, secret []byte) ([]byte, []byte) {
	creatorStr := creator.ToNonAD().String()
	responderStr := responder.ToNonAD().String()
	useCase := []byte(eventID + creatorStr + responderStr + string(whatsmeow.EncSecretEventResponse))
	key := hkdfutil.SHA256(secret, nil, useCase, 32)
	return key, fmt.Appendf(nil, "%s\x00%s", eventID, responderStr)
}

func decryptEventResponse(ctx context.Context, client *whatsmeow.Client, evt *events.Message) (*waE2E.EventResponseMessage, error) {
	enc := evt.Message.GetEncEventResponseMessage()
	key := enc.GetEventCreationMessageKey()
	creator, err := origSenderFromKey(evt.Info, key)
	if err != nil {
		return nil, err
	}
	secret, storedCreator, err := client.Store.MsgSecrets.GetMessageSecret(ctx, evt.Info.Chat, creator, key.GetID())
	if err != nil {
		return nil, err
	}
	if secret == nil {
		return nil, whatsmeow.ErrOriginalMessageSecretNotFound
	}
	var plaintext []byte
	for _, candidate := range []types.JID{creator, storedCreator} {
		if candidate.IsEmpty() {
			continue
		}
		aesKey, aad := eventResponseKey(evt.Info.Sender, key.GetID(), candidate, secret)
		if plaintext, err = gcmutil.Decrypt(aesKey, enc.GetEncIV(), enc.GetEncPayload(), aad); err == nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	var resp waE2E.EventResponseMessage
	if err := proto.Unmarshal(plaintext, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// handleRichMessage records polls and events, and consumes poll votes and
// event responses (which are not chat messages). It returns true when the
// message was fully handled and must not be stored as a chat message.
func handleRichMessage(client *whatsmeow.Client, store *MessageStore, msg *events.Message, chatJID, sender string, at time.Time, logger waLog.Logger) bool {
	if store == nil || msg.Message == nil {
		return false
	}
	ctx := context.Background()
	if poll := pollFromMessage(msg.Message); poll != nil {
		if err := store.SavePoll(msg.Info.ID, chatJID, sender, poll, at); err != nil {
			logger.Warnf("Failed to store poll %s: %v", msg.Info.ID, err)
		}
		return false
	}
	if ev := msg.Message.GetEventMessage(); ev != nil {
		if err := store.SaveEvent(msg.Info.ID, chatJID, sender, ev, at); err != nil {
			logger.Warnf("Failed to store event %s: %v", msg.Info.ID, err)
		}
		return false
	}
	if update := msg.Message.GetPollUpdateMessage(); update != nil {
		pollID := update.GetPollCreationMessageKey().GetID()
		vote, err := client.DecryptPollVote(ctx, msg)
		if err != nil {
			logger.Warnf("Failed to decrypt poll vote on %s: %v", pollID, err)
			return true
		}
		options, err := store.pollOptions(pollID)
		if err != nil {
			logger.Warnf("Poll vote for unknown poll %s: %v", pollID, err)
			return true
		}
		chosen := matchPollHashes(options, vote.GetSelectedOptions())
		if err := store.SavePollVote(pollID, sender, chosen, at); err != nil {
			logger.Warnf("Failed to store poll vote on %s: %v", pollID, err)
		}
		emitGatewayPollVote(msg.Info, pollID, chosen)
		if richShouldForward(msg) {
			SendPollVoteWebhook(sender, chatJID, msg.Info.IsFromMe, msg.Info.ID, pollID, chosen)
		}
		return true
	}
	if add := msg.Message.GetPollAddOptionMessage(); add != nil {
		recordAddedOption(store, add, logger)
		return true
	}
	if secret := msg.Message.GetSecretEncryptedMessage(); secret != nil && secret.GetSecretEncType() == waE2E.SecretEncryptedMessage_POLL_ADD_OPTION {
		inner, err := client.DecryptSecretEncryptedMessage(ctx, msg)
		if err != nil {
			logger.Warnf("Failed to decrypt added poll option: %v", err)
			return true
		}
		if add := inner.GetPollAddOptionMessage(); add != nil {
			recordAddedOption(store, add, logger)
		} else if poll := pollFromMessage(inner); poll != nil {
			pollID := secret.GetTargetMessageKey().GetID()
			for _, o := range poll.GetOptions() {
				if err := store.AddPollOption(pollID, o.GetOptionName()); err != nil {
					logger.Warnf("Failed to add option to poll %s: %v", pollID, err)
				}
			}
		}
		return true
	}
	if enc := msg.Message.GetEncEventResponseMessage(); enc != nil {
		eventID := enc.GetEventCreationMessageKey().GetID()
		resp, err := decryptEventResponse(ctx, client, msg)
		if err != nil {
			logger.Warnf("Failed to decrypt event response on %s: %v", eventID, err)
			return true
		}
		label := eventResponseLabel(resp.GetResponse())
		if err := store.SaveEventResponse(eventID, sender, label, resp.GetExtraGuestCount(), at); err != nil {
			logger.Warnf("Failed to store event response on %s: %v", eventID, err)
		}
		if richShouldForward(msg) {
			SendEventResponseWebhook(sender, chatJID, msg.Info.IsFromMe, msg.Info.ID, eventID, label, resp.GetExtraGuestCount())
		}
		return true
	}
	return false
}

func recordAddedOption(store *MessageStore, add *waE2E.PollAddOptionMessage, logger waLog.Logger) {
	pollID := add.GetPollCreationMessageKey().GetID()
	if err := store.AddPollOption(pollID, add.GetAddOption().GetOptionName()); err != nil {
		logger.Warnf("Failed to add option to poll %s: %v", pollID, err)
	}
}

type sentRich struct {
	id      string
	chatJID string
}

func sendRichMessage(client *whatsmeow.Client, store *MessageStore, recipient string, msg *waE2E.Message, content, mediaType string, extra ...whatsmeow.SendRequestExtra) (sentRich, error) {
	if !sendGuard.allows(recipient) {
		return sentRich{}, fmt.Errorf("recipient not in send allowlist")
	}
	if !client.IsConnected() {
		return sentRich{}, fmt.Errorf("not connected to WhatsApp")
	}
	storageJID := types.JID{User: recipient, Server: types.DefaultUserServer}
	if strings.Contains(recipient, "@") {
		parsed, err := types.ParseJID(recipient)
		if err != nil {
			return sentRich{}, fmt.Errorf("invalid recipient: %v", err)
		}
		storageJID = parsed
	}
	target, err := resolveRecipientJID(client, recipient)
	if err != nil {
		return sentRich{}, err
	}
	if target.Server == types.GroupServer {
		if err := warmGroupCache(client, target); err != nil {
			return sentRich{}, fmt.Errorf("failed to get group members: %v", err)
		}
	}
	resp, err := client.SendMessage(context.Background(), target, msg, extra...)
	if err != nil {
		return sentRich{}, err
	}
	chatJID := resolveUserJID(client, storageJID, types.EmptyJID).String()
	if store != nil && client.Store != nil && client.Store.ID != nil {
		at := resp.Timestamp
		if at.IsZero() {
			at = time.Now()
		}
		if err := store.StoreChat(chatJID, "", at); err != nil {
			fmt.Printf("Warning: failed to store outbound chat metadata: %v\n", err)
		}
		if err := store.StoreMessage(resp.ID, chatJID, client.Store.ID.User, content, at, true, mediaType, "", "", nil, nil, nil, 0, ""); err != nil {
			fmt.Printf("Warning: failed to persist outbound %s: %v\n", mediaType, err)
		}
	}
	return sentRich{id: resp.ID, chatJID: chatJID}, nil
}

func cleanOptions(options []string) ([]string, error) {
	seen := map[string]bool{}
	out := []string{}
	for _, o := range options {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		if seen[o] {
			return nil, fmt.Errorf("duplicate option %q", o)
		}
		seen[o] = true
		out = append(out, o)
	}
	if len(out) < 2 || len(out) > maxPollOptions {
		return nil, fmt.Errorf("a poll needs 2 to %d distinct options", maxPollOptions)
	}
	return out, nil
}

func buildPoll(client *whatsmeow.Client, req PollSendRequest) (*waE2E.Message, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	options, err := cleanOptions(req.Options)
	if err != nil {
		return nil, err
	}
	selectable := req.SelectableCount
	if selectable < 0 || selectable > len(options) {
		return nil, fmt.Errorf("selectable_count must be between 0 (any number) and %d", len(options))
	}
	if req.EndTime != 0 && req.EndTime <= time.Now().Unix() {
		return nil, fmt.Errorf("end_time must be in the future")
	}
	poll := &waE2E.PollCreationMessage{
		Name:                   proto.String(name),
		SelectableOptionsCount: proto.Uint32(uint32(selectable)),
	}
	for _, o := range options {
		poll.Options = append(poll.Options, &waE2E.PollCreationMessage_Option{OptionName: proto.String(o)})
	}
	if req.HideVoterNames {
		poll.HideParticipantName = proto.Bool(true)
	}
	if req.EndTime > 0 {
		poll.EndTime = proto.Int64(req.EndTime)
	}
	if req.AllowAddOption {
		poll.AllowAddOption = proto.Bool(true)
	}
	// Always the v1 field: whatsmeow only tags v1 polls as stanza type "poll"
	// with the creation meta node, which group members' phones need to render it.
	return &waE2E.Message{
		PollCreationMessage: poll,
		MessageContextInfo:  &waE2E.MessageContextInfo{MessageSecret: random.Bytes(32)},
	}, nil
}

func vcardEscape(s string) string {
	return strings.NewReplacer("\\", "\\\\", ";", "\\;", ",", "\\,", "\n", "\\n").Replace(strings.TrimSpace(s))
}

func buildVCard(c ContactCard) (string, error) {
	name := strings.TrimSpace(c.Name)
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, c.Phone)
	if name == "" || len(digits) < 8 {
		return "", fmt.Errorf("each contact needs a name and a phone number with country code")
	}
	lines := []string{"BEGIN:VCARD", "VERSION:3.0", "FN:" + vcardEscape(name), "N:;" + vcardEscape(name) + ";;;"}
	if c.Organization != "" {
		lines = append(lines, "ORG:"+vcardEscape(c.Organization))
	}
	lines = append(lines, fmt.Sprintf("TEL;type=CELL;type=VOICE;waid=%s:+%s", digits, digits))
	if c.Email != "" {
		lines = append(lines, "EMAIL;type=INTERNET:"+vcardEscape(c.Email))
	}
	lines = append(lines, "END:VCARD")
	return strings.Join(lines, "\n"), nil
}

func buildContacts(req ContactsSendRequest) (*waE2E.Message, string, error) {
	if len(req.Contacts) == 0 {
		return nil, "", fmt.Errorf("contacts is required")
	}
	cards := make([]*waE2E.ContactMessage, 0, len(req.Contacts))
	names := []string{}
	for _, c := range req.Contacts {
		vcard, err := buildVCard(c)
		if err != nil {
			return nil, "", err
		}
		name := strings.TrimSpace(c.Name)
		names = append(names, name)
		cards = append(cards, &waE2E.ContactMessage{DisplayName: proto.String(name), Vcard: proto.String(vcard)})
	}
	content := "[Contato] " + strings.Join(names, ", ")
	if len(cards) == 1 {
		return &waE2E.Message{ContactMessage: cards[0]}, content, nil
	}
	return &waE2E.Message{ContactsArrayMessage: &waE2E.ContactsArrayMessage{
		DisplayName: proto.String(fmt.Sprintf("%d contatos", len(cards))),
		Contacts:    cards,
	}}, content, nil
}

func isAnimatedSource(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".gif", ".mp4", ".webm", ".mov", ".mkv":
		return true
	}
	return false
}

func stickerFFmpegArgs(in, out string, animated bool, quality int) []string {
	scale := fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,format=rgba,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=0x00000000", stickerSide, stickerSide, stickerSide, stickerSide)
	args := []string{"-nostdin", "-y", "-hide_banner", "-loglevel", "error", "-i", in}
	if animated {
		args = append(args, "-t", fmt.Sprint(maxStickerSeconds), "-vf", "fps=12,"+scale, "-loop", "0", "-an", "-c:v", "libwebp", "-q:v", fmt.Sprint(quality), "-compression_level", "3")
	} else {
		args = append(args, "-vf", scale, "-frames:v", "1", "-c:v", "libwebp", "-q:v", fmt.Sprint(quality))
	}
	return append(args, out)
}

func stickerLimit(animated bool) int {
	if animated {
		return 500 * 1024
	}
	return 100 * 1024
}

func convertToSticker(path string) ([]byte, bool, error) {
	animated := isAnimatedSource(path)
	out, err := os.CreateTemp("", "sticker-*.webp")
	if err != nil {
		return nil, false, err
	}
	out.Close()
	defer os.Remove(out.Name())
	var data []byte
	for _, quality := range []int{80, 55, 30} {
		if animated {
			quality -= 20
		}
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		output, runErr := exec.CommandContext(ctx, "ffmpeg", stickerFFmpegArgs(path, out.Name(), animated, quality)...).CombinedOutput()
		cancel()
		if runErr != nil {
			return nil, false, fmt.Errorf("ffmpeg failed: %v: %s", runErr, strings.TrimSpace(string(output)))
		}
		if data, err = os.ReadFile(out.Name()); err != nil {
			return nil, false, err
		}
		if len(data) <= stickerLimit(animated) {
			return data, animated, nil
		}
	}
	return nil, false, fmt.Errorf("sticker is %d KB even at low quality; WhatsApp accepts up to %d KB", len(data)/1024, stickerLimit(animated)/1024)
}

func buildSticker(client *whatsmeow.Client, path string) (*waE2E.Message, error) {
	data, animated, err := convertToSticker(path)
	if err != nil {
		return nil, err
	}
	up, err := client.Upload(context.Background(), data, whatsmeow.MediaImage)
	if err != nil {
		return nil, fmt.Errorf("upload failed: %v", err)
	}
	return &waE2E.Message{StickerMessage: &waE2E.StickerMessage{
		URL:               proto.String(up.URL),
		DirectPath:        proto.String(up.DirectPath),
		MediaKey:          up.MediaKey,
		Mimetype:          proto.String("image/webp"),
		FileEncSHA256:     up.FileEncSHA256,
		FileSHA256:        up.FileSHA256,
		FileLength:        proto.Uint64(up.FileLength),
		Width:             proto.Uint32(stickerSide),
		Height:            proto.Uint32(stickerSide),
		IsAnimated:        proto.Bool(animated),
		MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
	}}, nil
}

func buildEvent(req EventSendRequest) (*waE2E.Message, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	if req.StartTime <= 0 {
		return nil, fmt.Errorf("start_time (unix seconds) is required")
	}
	if req.EndTime != 0 && req.EndTime < req.StartTime {
		return nil, fmt.Errorf("end_time must be after start_time")
	}
	ev := &waE2E.EventMessage{
		Name:               proto.String(name),
		StartTime:          proto.Int64(req.StartTime),
		ExtraGuestsAllowed: proto.Bool(req.ExtraGuestsAllowed),
		IsCanceled:         proto.Bool(req.Canceled),
	}
	description := strings.TrimSpace(req.Description)
	joinLink := strings.TrimSpace(req.JoinLink)
	if joinLink != "" && !isWhatsAppCallLink(joinLink) {
		// The event card only understands WhatsApp call links in joinLink; any other
		// link there keeps the event from rendering, so it goes in the description.
		if !strings.Contains(description, joinLink) {
			description = strings.TrimSpace(description + "\n\n" + joinLink)
		}
		joinLink = ""
	}
	if description != "" {
		ev.Description = proto.String(description)
	}
	if req.EndTime > 0 {
		ev.EndTime = proto.Int64(req.EndTime)
	}
	if joinLink != "" {
		ev.JoinLink = proto.String(joinLink)
	}
	if req.ScheduleCall {
		ev.IsScheduleCall = proto.Bool(true)
	}
	if req.ReminderMinutes < 0 {
		return nil, fmt.Errorf("reminder_minutes cannot be negative")
	}
	if req.ReminderMinutes > 0 {
		ev.HasReminder = proto.Bool(true)
		ev.ReminderOffsetSec = proto.Int64(req.ReminderMinutes * 60)
	}
	if req.LocationName != "" || req.LocationAddress != "" || req.Latitude != 0 || req.Longitude != 0 {
		ev.Location = &waE2E.LocationMessage{
			Name:             proto.String(req.LocationName),
			Address:          proto.String(req.LocationAddress),
			DegreesLatitude:  proto.Float64(req.Latitude),
			DegreesLongitude: proto.Float64(req.Longitude),
		}
	}
	return &waE2E.Message{
		EventMessage:       ev,
		MessageContextInfo: &waE2E.MessageContextInfo{MessageSecret: random.Bytes(32)},
	}, nil
}

var pixKeyTypes = map[string]string{
	"cpf": "CPF", "cnpj": "CNPJ", "email": "EMAIL", "e-mail": "EMAIL", "phone": "PHONE", "telefone": "PHONE",
	"celular": "PHONE", "evp": "EVP", "random": "EVP", "aleatoria": "EVP", "aleatória": "EVP",
}

func normalizePixKeyType(t string) (string, error) {
	if v, ok := pixKeyTypes[strings.ToLower(strings.TrimSpace(t))]; ok {
		return v, nil
	}
	return "", fmt.Errorf("key_type must be CPF, CNPJ, EMAIL, PHONE or EVP")
}

func pixKeyLabel(keyType string) string {
	switch keyType {
	case "EMAIL":
		return "e-mail"
	case "PHONE":
		return "telefone"
	case "EVP":
		return "aleatória"
	}
	return keyType
}

func formatBRL(cents int64) string {
	whole := fmt.Sprint(cents / 100)
	var b strings.Builder
	for i, r := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(r)
	}
	return fmt.Sprintf("R$ %s,%02d", b.String(), cents%100)
}

func pixText(req PixSendRequest, keyType, brCode string) string {
	lines := []string{"*Pix*"}
	if req.Description != "" {
		lines = append(lines, req.Description)
	}
	if req.AmountCents > 0 {
		lines = append(lines, "Valor: "+formatBRL(req.AmountCents))
	}
	lines = append(lines, "Favorecido: "+req.MerchantName, fmt.Sprintf("Chave (%s): %s", pixKeyLabel(keyType), req.Key))
	if brCode != "" {
		lines = append(lines, "", "Pix copia e cola:", brCode)
	}
	return strings.Join(lines, "\n")
}

func pixPaymentInfoParams(req PixSendRequest, keyType string) string {
	amount := map[string]int64{"value": req.AmountCents, "offset": 100}
	itemName := req.Description
	if itemName == "" {
		itemName = "Pix"
	}
	ref := req.TxID
	if ref == "" {
		ref = strings.ToUpper(fmt.Sprintf("%X", random.Bytes(5)))
	}
	params := map[string]any{
		"currency":     "BRL",
		"total_amount": amount,
		"reference_id": ref,
		"type":         "physical-goods",
		"order": map[string]any{
			"status":     "pending",
			"subtotal":   amount,
			"order_type": "ORDER",
			"items": []map[string]any{{
				"name": itemName, "amount": amount, "quantity": 1, "sale_amount": amount,
			}},
		},
		"payment_settings": []map[string]any{{
			"type": "pix_static_code",
			"pix_static_code": map[string]string{
				"merchant_name": req.MerchantName, "key": req.Key, "key_type": keyType,
			},
		}},
		"share_payment_status": false,
	}
	raw, _ := json.Marshal(params)
	return string(raw)
}

func buildPixCard(req PixSendRequest, keyType string) (*waE2E.Message, []waBinary.Node) {
	body := pixText(PixSendRequest{Description: req.Description, AmountCents: req.AmountCents, MerchantName: req.MerchantName, Key: req.Key}, keyType, "")
	msg := &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String(body)},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
			Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{{
				Name:             proto.String("payment_info"),
				ButtonParamsJSON: proto.String(pixPaymentInfoParams(req, keyType)),
			}},
			MessageVersion: proto.Int32(1),
		}},
	}}
	nodes := []waBinary.Node{{
		Tag: "biz",
		Content: []waBinary.Node{{
			Tag:   "interactive",
			Attrs: waBinary.Attrs{"type": "native_flow", "v": "1"},
			Content: []waBinary.Node{{
				Tag:   "native_flow",
				Attrs: waBinary.Attrs{"v": "9", "name": "payment_info"},
			}},
		}},
	}}
	return msg, nodes
}

func validatePix(req *PixSendRequest) (string, error) {
	req.Key = strings.TrimSpace(req.Key)
	req.MerchantName = strings.TrimSpace(req.MerchantName)
	req.Description = strings.TrimSpace(req.Description)
	if req.Key == "" || req.MerchantName == "" {
		return "", fmt.Errorf("key and merchant_name are required")
	}
	if req.AmountCents < 0 {
		return "", fmt.Errorf("amount_cents cannot be negative")
	}
	keyType, err := normalizePixKeyType(req.KeyType)
	if err != nil {
		return "", err
	}
	switch req.Mode {
	case "":
		req.Mode = "card"
	case "card", "text", "both":
	default:
		return "", fmt.Errorf("mode must be card, text or both")
	}
	return keyType, nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, richSendResult{Message: "Invalid request format"})
		return false
	}
	return true
}

func writeRich(w http.ResponseWriter, sent sentRich, err error, what string) {
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, richSendResult{Message: fmt.Sprintf("Error sending %s: %v", what, err)})
		return
	}
	writeJSON(w, http.StatusOK, richSendResult{Success: true, Message: what + " sent", ID: sent.id})
}

func registerRichMessageEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, store *MessageStore, allowedMediaRoots []string) {
	mux.HandleFunc("/api/send-poll", auth(func(w http.ResponseWriter, r *http.Request) {
		var req PollSendRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		msg, err := buildPoll(client, req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: err.Error()})
			return
		}
		poll := pollFromMessage(msg)
		sent, err := sendRichMessage(client, store, req.Recipient, msg, describePoll(poll), "poll")
		if err == nil && store != nil {
			if saveErr := store.SavePoll(sent.id, sent.chatJID, client.Store.ID.User, poll, time.Now()); saveErr != nil {
				fmt.Printf("Warning: failed to store sent poll: %v\n", saveErr)
			}
		}
		writeRich(w, sent, err, "poll")
	}))

	mux.HandleFunc("/api/send-contact", auth(func(w http.ResponseWriter, r *http.Request) {
		var req ContactsSendRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		msg, content, err := buildContacts(req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: err.Error()})
			return
		}
		sent, err := sendRichMessage(client, store, req.Recipient, msg, content, "contact")
		writeRich(w, sent, err, "contact")
	}))

	mux.HandleFunc("/api/send-sticker", auth(func(w http.ResponseWriter, r *http.Request) {
		var req StickerSendRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		path, err := validateMediaPath(req.MediaPath, allowedMediaRoots)
		if err != nil {
			writeJSON(w, http.StatusForbidden, richSendResult{Message: fmt.Sprintf("media_path rejected: %v", err)})
			return
		}
		if !sendGuard.allows(req.Recipient) {
			writeJSON(w, http.StatusForbidden, richSendResult{Message: "recipient not in send allowlist"})
			return
		}
		msg, err := buildSticker(client, path)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: err.Error()})
			return
		}
		sent, err := sendRichMessage(client, store, req.Recipient, msg, "[Figurinha]", "sticker")
		writeRich(w, sent, err, "sticker")
	}))

	mux.HandleFunc("/api/send-event", auth(func(w http.ResponseWriter, r *http.Request) {
		var req EventSendRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		switch req.CallType {
		case "", "voice", "video":
		default:
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: "call_type must be voice, video or empty"})
			return
		}
		if req.ScheduleCall && req.CallType == "" && !isWhatsAppCallLink(req.JoinLink) {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: "schedule_call needs call_type (voice or video)"})
			return
		}
		msg, err := buildEvent(req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: err.Error()})
			return
		}
		if req.CallType != "" && msg.GetEventMessage().GetJoinLink() == "" {
			if !sendGuard.allows(req.Recipient) {
				writeJSON(w, http.StatusForbidden, richSendResult{Message: "recipient not in send allowlist"})
				return
			}
			link, linkErr := createCallLink(client, req.CallType, req.StartTime)
			if linkErr != nil {
				writeJSON(w, http.StatusBadGateway, richSendResult{Message: fmt.Sprintf("could not create the WhatsApp call link: %v", linkErr)})
				return
			}
			msg.EventMessage.JoinLink = proto.String(link)
		}
		sent, err := sendRichMessage(client, store, req.Recipient, msg, describeEvent(msg.GetEventMessage()), "event")
		if err == nil && store != nil {
			if saveErr := store.SaveEvent(sent.id, sent.chatJID, client.Store.ID.User, msg.GetEventMessage(), time.Now()); saveErr != nil {
				fmt.Printf("Warning: failed to store sent event: %v\n", saveErr)
			}
		}
		writeRich(w, sent, err, "event")
	}))

	mux.HandleFunc("/api/send-pix", auth(func(w http.ResponseWriter, r *http.Request) {
		var req PixSendRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		keyType, err := validatePix(&req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: err.Error()})
			return
		}
		brCode := ""
		if req.City != "" {
			if brCode, err = buildPixBRCode(req.Key, req.MerchantName, req.City, req.TxID, req.AmountCents); err != nil {
				writeJSON(w, http.StatusBadRequest, richSendResult{Message: err.Error()})
				return
			}
		}
		result := richSendResult{BRCode: brCode}
		if req.Mode == "card" || req.Mode == "both" {
			msg, nodes := buildPixCard(req, keyType)
			sent, err := sendRichMessage(client, store, req.Recipient, msg, pixText(req, keyType, ""), "pix", whatsmeow.SendRequestExtra{AdditionalNodes: &nodes})
			if err != nil {
				writeRich(w, sent, err, "pix card")
				return
			}
			result.IDs = append(result.IDs, sent.id)
		}
		if req.Mode == "text" || req.Mode == "both" {
			text := pixText(req, keyType, brCode)
			if req.Mode == "both" && brCode != "" {
				text = brCode
			}
			sent, err := sendRichMessage(client, store, req.Recipient, &waE2E.Message{Conversation: proto.String(text)}, text, "")
			if err != nil {
				writeRich(w, sent, err, "pix text")
				return
			}
			result.IDs = append(result.IDs, sent.id)
		}
		result.Success, result.Message, result.ID = true, "pix sent", result.IDs[0]
		writeJSON(w, http.StatusOK, result)
	}))

	mux.HandleFunc("/api/poll-results", auth(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("message_id")
		if id == "" {
			http.Error(w, "message_id is required", http.StatusBadRequest)
			return
		}
		res, err := store.PollResults(id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/api/event-responses", auth(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("message_id")
		if id == "" {
			http.Error(w, "message_id is required", http.StatusBadRequest)
			return
		}
		res, err := store.EventResponses(id)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	}))
}

type PollOptionResult struct {
	Name   string   `json:"name"`
	Votes  int      `json:"votes"`
	Voters []string `json:"voters"`
}

type PollResults struct {
	MessageID       string             `json:"message_id"`
	ChatJID         string             `json:"chat_jid"`
	Name            string             `json:"name"`
	SelectableCount int                `json:"selectable_count"`
	HideVoterNames  bool               `json:"hide_voter_names"`
	AllowAddOption  bool               `json:"allow_add_option"`
	EndTime         int64              `json:"end_time,omitempty"`
	Closed          bool               `json:"closed"`
	Options         []PollOptionResult `json:"options"`
	TotalVoters     int                `json:"total_voters"`
}

func (store *MessageStore) PollResults(id string) (PollResults, error) {
	res := PollResults{MessageID: id}
	var raw string
	err := store.db.QueryRow(`SELECT chat_jid, name, options, selectable_count, hide_voter_names, allow_add_option, end_time FROM polls WHERE message_id = ?`, id).
		Scan(&res.ChatJID, &res.Name, &raw, &res.SelectableCount, &res.HideVoterNames, &res.AllowAddOption, &res.EndTime)
	if err == sql.ErrNoRows {
		return res, fmt.Errorf("poll %s not found (only polls seen by this bridge since it started recording polls are known)", id)
	} else if err != nil {
		return res, err
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return res, err
	}
	res.Closed = res.EndTime > 0 && time.Now().Unix() >= res.EndTime
	index := map[string]int{}
	for i, n := range names {
		index[n] = i
		res.Options = append(res.Options, PollOptionResult{Name: n, Voters: []string{}})
	}
	rows, err := store.db.Query(`SELECT voter, options FROM poll_votes WHERE poll_id = ? ORDER BY updated_at`, id)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	for rows.Next() {
		var voter, chosenRaw string
		if err := rows.Scan(&voter, &chosenRaw); err != nil {
			return res, err
		}
		var chosen []string
		_ = json.Unmarshal([]byte(chosenRaw), &chosen)
		if len(chosen) == 0 {
			continue
		}
		res.TotalVoters++
		for _, c := range chosen {
			if i, ok := index[c]; ok {
				res.Options[i].Votes++
				res.Options[i].Voters = append(res.Options[i].Voters, voter)
			}
		}
	}
	return res, rows.Err()
}

type EventResponses struct {
	MessageID   string              `json:"message_id"`
	ChatJID     string              `json:"chat_jid"`
	Name        string              `json:"name"`
	StartTime   int64               `json:"start_time"`
	EndTime     int64               `json:"end_time"`
	Location    string              `json:"location"`
	Canceled    bool                `json:"canceled"`
	Responses   map[string][]string `json:"responses"`
	ExtraGuests int                 `json:"extra_guests"`
}

func (store *MessageStore) EventResponses(id string) (EventResponses, error) {
	res := EventResponses{MessageID: id, Responses: map[string][]string{"going": {}, "not_going": {}, "maybe": {}}}
	err := store.db.QueryRow(`SELECT chat_jid, name, start_time, end_time, location, canceled FROM wa_events WHERE message_id = ?`, id).
		Scan(&res.ChatJID, &res.Name, &res.StartTime, &res.EndTime, &res.Location, &res.Canceled)
	if err == sql.ErrNoRows {
		return res, fmt.Errorf("event %s not found (only events seen by this bridge since it started recording events are known)", id)
	} else if err != nil {
		return res, err
	}
	rows, err := store.db.Query(`SELECT responder, response, extra_guests FROM wa_event_responses WHERE event_id = ? ORDER BY updated_at`, id)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	for rows.Next() {
		var who, resp string
		var extra int
		if err := rows.Scan(&who, &resp, &extra); err != nil {
			return res, err
		}
		res.Responses[resp] = append(res.Responses[resp], who)
		if resp == "going" {
			res.ExtraGuests += extra
		}
	}
	return res, rows.Err()
}

// createCallLink asks WhatsApp for a new call link, like the "WhatsApp call link"
// switch in the event form. callType is voice or video.
func createCallLink(client *whatsmeow.Client, callType string, startTime int64) (string, error) {
	if callType == "voice" {
		callType = "audio"
	}
	internals := client.DangerousInternals()
	id := internals.GenerateRequestID()
	ch := internals.WaitResponse(id)
	content := waBinary.Node{Tag: "link_create", Attrs: waBinary.Attrs{"media": callType}}
	if startTime > 0 {
		content.Content = []waBinary.Node{{Tag: "event", Attrs: waBinary.Attrs{"start_time": fmt.Sprint(startTime)}}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := internals.SendNode(ctx, waBinary.Node{
		Tag:     "call",
		Attrs:   waBinary.Attrs{"id": id, "to": types.NewJID("", "call")},
		Content: []waBinary.Node{content},
	})
	if err != nil {
		internals.CancelResponse(id, ch)
		return "", err
	}
	select {
	case resp := <-ch:
		if resp == nil {
			return "", fmt.Errorf("connection closed while creating the call link")
		}
		child, ok := resp.GetOptionalChildByTag("link_create")
		token, _ := child.Attrs["token"].(string)
		if !ok || token == "" {
			return "", fmt.Errorf("unexpected answer from WhatsApp: %s", resp.String())
		}
		linkType := "voice"
		if callType == "video" {
			linkType = "video"
		}
		return fmt.Sprintf("https://call.whatsapp.com/%s/%s", linkType, token), nil
	case <-ctx.Done():
		internals.CancelResponse(id, ch)
		return "", fmt.Errorf("WhatsApp did not answer the call link request")
	}
}

func messageFieldNames(msg *waE2E.Message) string {
	if msg == nil {
		return ""
	}
	names := []string{}
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		names = append(names, string(fd.Name()))
		return true
	})
	return strings.Join(names, ",")
}

func richShouldForward(msg *events.Message) bool {
	return msg.Info.Chat != types.StatusBroadcastJID && webhooksEnabled() && (forwardSelfMessages || !msg.Info.IsFromMe)
}

func isWhatsAppCallLink(link string) bool {
	return strings.HasPrefix(strings.TrimSpace(link), "https://call.whatsapp.com/")
}
