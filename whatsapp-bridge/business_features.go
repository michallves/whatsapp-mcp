package main

// WhatsApp Business extras for the gateway: catalog carts with their items, missed calls,
// native reply buttons and chat labels.
//
//   POST /api/order-details  {order_id, token}                      -> {success, order}
//   POST /api/send-buttons   {recipient, body, footer?, buttons}    -> {success, id}
//   GET  /api/labels                                                -> {success, business, labels}
//   POST /api/chat-label     {recipient, name, remove?}             -> {success, label_id}

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const (
	maxReplyButtons      = 3
	maxReplyButtonLength = 20
	maxButtonsBodyLength = 1024
	maxLabels            = 20
	labelColors          = 20
	orderDetailsTimeout  = 15 * time.Second
	labelsTimeout        = 45 * time.Second
)

var errNotBusinessAccount = errors.New("labels need a WhatsApp Business account")

// --- catalog cart ----------------------------------------------------------

type orderItemData struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Quantity  int    `json:"quantity"`
	Price1000 int64  `json:"price1000"`
	Currency  string `json:"currency"`
	Variant   string `json:"variant,omitempty"`
}

type orderDetailsData struct {
	ID        string          `json:"id"`
	Total1000 int64           `json:"total1000"`
	Currency  string          `json:"currency"`
	Items     []orderItemData `json:"items"`
}

func orderDetailsOf(d *types.OrderDetails) orderDetailsData {
	out := orderDetailsData{ID: d.ID, Total1000: d.Price.Total, Currency: d.Price.Currency, Items: []orderItemData{}}
	for _, p := range d.Products {
		out.Items = append(out.Items, orderItemData{
			ID: p.ID, Name: strings.TrimSpace(p.Name), Quantity: p.Quantity,
			Price1000: p.Price, Currency: p.Currency, Variant: p.VariantInfo.Properties,
		})
	}
	return out
}

func fetchOrderDetails(client *whatsmeow.Client, order *waE2E.OrderMessage) (orderDetailsData, error) {
	ctx, cancel := context.WithTimeout(context.Background(), orderDetailsTimeout)
	defer cancel()
	details, err := client.GetOrderDetails(ctx, order.GetOrderID(), order.GetToken())
	if err != nil {
		return orderDetailsData{}, err
	}
	return orderDetailsOf(details), nil
}

func hasReadableOrder(msg *waE2E.Message) bool {
	return msg.GetOrderMessage().GetOrderID() != "" && msg.GetOrderMessage().GetToken() != ""
}

func describeOrder(order *waE2E.OrderMessage) string {
	head := fmt.Sprintf("[Carrinho do catálogo] %d item(ns)", order.GetItemCount())
	if order.GetTotalAmount1000() > 0 {
		head += fmt.Sprintf(", total %s %.2f", order.GetTotalCurrencyCode(), float64(order.GetTotalAmount1000())/1000)
	}
	if note := strings.TrimSpace(order.GetMessage()); note != "" {
		head += "\n" + note
	}
	return head
}

func describeOrderItems(order orderDetailsData) string {
	lines := []string{}
	for _, i := range order.Items {
		lines = append(lines, fmt.Sprintf("%dx %s (%s %.2f)", i.Quantity, i.Name, i.Currency, float64(i.Price1000)/1000))
	}
	return strings.Join(lines, "\n")
}

// attachOrderDetails puts the cart items next to the raw orderMessage. A failure only leaves
// them out: the receiver still has the item count and the total of the message itself.
func attachOrderDetails(client *whatsmeow.Client, v *events.Message, data map[string]interface{}) {
	if !hasReadableOrder(v.Message) {
		return
	}
	details, err := fetchOrderDetails(client, v.Message.GetOrderMessage())
	if err != nil {
		fmt.Printf("gateway order %s: %v\n", v.Info.ID, err)
		return
	}
	data["orderDetails"] = details
}

// storeOrderItems completes the stored text of a cart with its items (instances read by the MCP).
func storeOrderItems(client *whatsmeow.Client, store *MessageStore, v *events.Message) {
	details, err := fetchOrderDetails(client, v.Message.GetOrderMessage())
	if err != nil || len(details.Items) == 0 {
		return
	}
	if _, err := store.db.Exec(`UPDATE messages SET content = ? WHERE id = ?`,
		describeOrder(v.Message.GetOrderMessage())+"\n"+describeOrderItems(details), v.Info.ID); err != nil {
		fmt.Printf("Warning: failed to store order items: %v\n", err)
	}
}

// --- missed calls ----------------------------------------------------------

// missedCall tells a call nobody answered from one taken or refused on another device.
func missedCall(result, reason string) bool {
	return result == "missed" && !strings.HasSuffix(reason, "_elsewhere")
}

func (store *MessageStore) callOutcome(callID, chatJID string) (result, callType string, isGroup, isFromMe bool, err error) {
	err = store.db.QueryRow(`SELECT result, call_type, is_group, is_from_me FROM calls WHERE call_id = ? AND chat_jid = ?`,
		callID, chatJID).Scan(&result, &callType, &isGroup, &isFromMe)
	return
}

func missedCallData(meta types.BasicCallMeta, callType string) map[string]interface{} {
	from := meta.CallCreator
	if from.IsEmpty() {
		from = meta.From
	}
	key := map[string]interface{}{"remoteJid": from.ToNonAD().String(), "fromMe": false, "id": meta.CallID}
	if !meta.CallCreatorAlt.IsEmpty() {
		key["remoteJidAlt"] = meta.CallCreatorAlt.ToNonAD().String()
	}
	return map[string]interface{}{"key": key, "callType": callType, "messageTimestamp": meta.Timestamp.Unix()}
}

func emitGatewayMissedCall(store *MessageStore, v *events.CallTerminate) {
	if !gatewayEventsEnabled() {
		return
	}
	result, callType, isGroup, isFromMe, err := store.callOutcome(v.CallID, callChatJID(v.BasicCallMeta))
	if err != nil || isGroup || isFromMe || !missedCall(result, v.Reason) {
		return
	}
	emitGatewayEvent("call.missed", missedCallData(v.BasicCallMeta, callType))
}

// --- reply buttons ---------------------------------------------------------

type ReplyButton struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

type ButtonsSendRequest struct {
	Recipient string        `json:"recipient"`
	Body      string        `json:"body"`
	Footer    string        `json:"footer,omitempty"`
	Buttons   []ReplyButton `json:"buttons"`
}

func buildReplyButtons(req ButtonsSendRequest) (*waE2E.Message, []waBinary.Node, error) {
	body := strings.TrimSpace(req.Body)
	if body == "" || utf8.RuneCountInString(body) > maxButtonsBodyLength {
		return nil, nil, fmt.Errorf("body needs 1 to %d characters", maxButtonsBodyLength)
	}
	if len(req.Buttons) < 1 || len(req.Buttons) > maxReplyButtons {
		return nil, nil, fmt.Errorf("a message needs 1 to %d buttons", maxReplyButtons)
	}
	ids, texts := map[string]bool{}, map[string]bool{}
	buttons := []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{}
	for i, b := range req.Buttons {
		text := strings.TrimSpace(b.Text)
		if text == "" || utf8.RuneCountInString(text) > maxReplyButtonLength {
			return nil, nil, fmt.Errorf("button text needs 1 to %d characters", maxReplyButtonLength)
		}
		id := strings.TrimSpace(b.ID)
		if id == "" {
			id = "b" + strconv.Itoa(i+1)
		}
		if ids[id] || texts[text] {
			return nil, nil, fmt.Errorf("duplicate button %q", text)
		}
		ids[id], texts[text] = true, true
		params, _ := json.Marshal(map[string]string{"display_text": text, "id": id})
		buttons = append(buttons, &waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{
			Name: proto.String("quick_reply"), ButtonParamsJSON: proto.String(string(params)),
		})
	}
	card := &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String(body)},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
			Buttons: buttons, MessageParamsJSON: proto.String("{}"), MessageVersion: proto.Int32(1),
		}},
	}
	if footer := strings.TrimSpace(req.Footer); footer != "" {
		card.Footer = &waE2E.InteractiveMessage_Footer{Text: proto.String(footer)}
	}
	nodes := []waBinary.Node{{
		Tag: "biz",
		Content: []waBinary.Node{{
			Tag:   "interactive",
			Attrs: waBinary.Attrs{"type": "native_flow", "v": "1"},
			Content: []waBinary.Node{{
				Tag: "native_flow", Attrs: waBinary.Attrs{"v": "9", "name": "mixed"},
			}},
		}},
	}}
	return &waE2E.Message{InteractiveMessage: card}, nodes, nil
}

func describeButtons(req ButtonsSendRequest) string {
	lines := []string{strings.TrimSpace(req.Body)}
	for _, b := range req.Buttons {
		lines = append(lines, "["+strings.TrimSpace(b.Text)+"]")
	}
	return strings.Join(lines, "\n")
}

// --- labels ----------------------------------------------------------------

type waLabel struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Color int32  `json:"color"`
}

func ensureLabelsSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS wa_labels (
			label_id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			color INTEGER NOT NULL DEFAULT 0,
			deleted INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS wa_chat_labels (
			label_id TEXT NOT NULL,
			chat_jid TEXT NOT NULL,
			PRIMARY KEY (label_id, chat_jid)
		);
		CREATE TABLE IF NOT EXISTS wa_label_sync (id INTEGER PRIMARY KEY CHECK (id = 1), synced_at TIMESTAMP);
	`)
	return err
}

func (store *MessageStore) SaveLabel(id, name string, color int32, deleted bool) error {
	_, err := store.db.Exec(`INSERT INTO wa_labels (label_id, name, color, deleted) VALUES (?, ?, ?, ?)
		ON CONFLICT(label_id) DO UPDATE SET deleted = excluded.deleted,
			name = CASE WHEN excluded.name = '' THEN name ELSE excluded.name END,
			color = CASE WHEN excluded.name = '' THEN color ELSE excluded.color END`, id, name, color, deleted)
	return err
}

func (store *MessageStore) SaveChatLabel(labelID, chatJID string, labeled bool) error {
	query := `DELETE FROM wa_chat_labels WHERE label_id = ? AND chat_jid = ?`
	if labeled {
		query = `INSERT OR IGNORE INTO wa_chat_labels (label_id, chat_jid) VALUES (?, ?)`
	}
	_, err := store.db.Exec(query, labelID, chatJID)
	return err
}

func (store *MessageStore) Labels() ([]waLabel, error) {
	rows, err := store.db.Query(`SELECT label_id, name, color FROM wa_labels WHERE deleted = 0 AND name <> '' ORDER BY CAST(label_id AS INTEGER)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	labels := []waLabel{}
	for rows.Next() {
		var l waLabel
		if err := rows.Scan(&l.ID, &l.Name, &l.Color); err != nil {
			return nil, err
		}
		labels = append(labels, l)
	}
	return labels, rows.Err()
}

func (store *MessageStore) chatHasLabel(labelID, chatJID string) bool {
	var one int
	return store.db.QueryRow(`SELECT 1 FROM wa_chat_labels WHERE label_id = ? AND chat_jid = ?`, labelID, chatJID).Scan(&one) == nil
}

func (store *MessageStore) nextLabelID() (string, error) {
	var top sql.NullInt64
	if err := store.db.QueryRow(`SELECT MAX(CAST(label_id AS INTEGER)) FROM wa_labels`).Scan(&top); err != nil {
		return "", err
	}
	return strconv.FormatInt(top.Int64+1, 10), nil
}

func labelByName(labels []waLabel, name string) (waLabel, bool) {
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l.Name), strings.TrimSpace(name)) {
			return l, true
		}
	}
	return waLabel{}, false
}

func handleLabelEvent(store *MessageStore, evt interface{}) {
	var err error
	switch v := evt.(type) {
	case *events.LabelEdit:
		err = store.SaveLabel(v.LabelID, v.Action.GetName(), v.Action.GetColor(), v.Action.GetDeleted())
	case *events.LabelAssociationChat:
		err = store.SaveChatLabel(v.LabelID, v.JID.ToNonAD().String(), v.Action.GetLabeled())
	}
	if err != nil {
		fmt.Printf("Warning: failed to store label event: %v\n", err)
	}
}

func isBusinessPlatform(platform string) bool {
	return platform == "smbi" || platform == "smba"
}

// labelsMu serializes label changes: two new labels at once would get the same id.
var labelsMu sync.Mutex

// ensureLabelsSynced reads the labels of the phone once. Later changes arrive as events.
func ensureLabelsSynced(ctx context.Context, client *whatsmeow.Client, store *MessageStore) error {
	var one int
	if store.db.QueryRow(`SELECT 1 FROM wa_label_sync WHERE id = 1`).Scan(&one) == nil {
		return nil
	}
	previous := client.EmitAppStateEventsOnFullSync
	client.EmitAppStateEventsOnFullSync = true
	err := client.FetchAppState(ctx, appstate.WAPatchRegular, true, false)
	client.EmitAppStateEventsOnFullSync = previous
	if err != nil {
		return fmt.Errorf("failed to read labels: %w", err)
	}
	_, err = store.db.Exec(`INSERT OR REPLACE INTO wa_label_sync (id, synced_at) VALUES (1, ?)`, time.Now())
	return err
}

type ChatLabelRequest struct {
	Recipient string   `json:"recipient"`
	Name      string   `json:"name"`
	Remove    []string `json:"remove,omitempty"`
}

// labelPlan is what has to change so the chat ends with the wanted label and without the others.
type labelPlan struct {
	add    string
	create bool
	remove []string
}

func planChatLabel(labels []waLabel, req ChatLabelRequest, has func(labelID string) bool) labelPlan {
	plan := labelPlan{}
	if name := strings.TrimSpace(req.Name); name != "" {
		if l, ok := labelByName(labels, name); !ok {
			plan.create = true
		} else if !has(l.ID) {
			plan.add = l.ID
		}
	}
	for _, name := range req.Remove {
		if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(req.Name)) {
			continue
		}
		if l, ok := labelByName(labels, name); ok && has(l.ID) {
			plan.remove = append(plan.remove, l.ID)
		}
	}
	return plan
}

func applyChatLabel(ctx context.Context, client *whatsmeow.Client, store *MessageStore, req ChatLabelRequest) (string, error) {
	labelsMu.Lock()
	defer labelsMu.Unlock()
	if client.Store == nil || !isBusinessPlatform(client.Store.Platform) {
		return "", errNotBusinessAccount
	}
	if err := ensureLabelsSynced(ctx, client, store); err != nil {
		return "", err
	}
	target, err := resolveRecipientJID(client, req.Recipient)
	if err != nil {
		return "", err
	}
	target = target.ToNonAD()
	labels, err := store.Labels()
	if err != nil {
		return "", err
	}
	plan := planChatLabel(labels, req, func(id string) bool { return store.chatHasLabel(id, target.String()) })
	if plan.create {
		if len(labels) >= maxLabels {
			return "", fmt.Errorf("the phone already has %d labels", len(labels))
		}
		id, err := store.nextLabelID()
		if err != nil {
			return "", err
		}
		color := int32(len(labels) % labelColors)
		name := strings.TrimSpace(req.Name)
		if err := client.SendAppState(ctx, appstate.BuildLabelEdit(id, name, color, false)); err != nil {
			return "", err
		}
		if err := store.SaveLabel(id, name, color, false); err != nil {
			return "", err
		}
		plan.add = id
	}
	set := func(id string, labeled bool) error {
		if err := client.SendAppState(ctx, appstate.BuildLabelChat(target, id, labeled)); err != nil {
			return err
		}
		return store.SaveChatLabel(id, target.String(), labeled)
	}
	for _, id := range plan.remove {
		if err := set(id, false); err != nil {
			return "", err
		}
	}
	if plan.add != "" {
		if err := set(plan.add, true); err != nil {
			return "", err
		}
	}
	return plan.add, nil
}

func registerBusinessFeatureEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, store *MessageStore) {
	mux.HandleFunc("/api/order-details", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			OrderID string `json:"order_id"`
			Token   string `json:"token"`
		}
		if !decodeJSON(w, r, &req) {
			return
		}
		if req.OrderID == "" || req.Token == "" {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: "order_id and token are required"})
			return
		}
		details, err := fetchOrderDetails(client, &waE2E.OrderMessage{OrderID: &req.OrderID, Token: &req.Token})
		if err != nil {
			writeJSON(w, http.StatusBadGateway, richSendResult{Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "order": details})
	}))

	mux.HandleFunc("/api/send-buttons", auth(func(w http.ResponseWriter, r *http.Request) {
		var req ButtonsSendRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		msg, nodes, err := buildReplyButtons(req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: err.Error()})
			return
		}
		sent, err := sendRichMessage(client, store, req.Recipient, msg, describeButtons(req), "interactive",
			whatsmeow.SendRequestExtra{AdditionalNodes: &nodes})
		writeRich(w, sent, err, "buttons")
	}))

	mux.HandleFunc("/api/labels", auth(func(w http.ResponseWriter, r *http.Request) {
		if client.Store == nil || !isBusinessPlatform(client.Store.Platform) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "business": false, "labels": []waLabel{}})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), labelsTimeout)
		defer cancel()
		labelsMu.Lock()
		defer labelsMu.Unlock()
		if err := ensureLabelsSynced(ctx, client, store); err != nil {
			writeJSON(w, http.StatusBadGateway, richSendResult{Message: err.Error()})
			return
		}
		labels, err := store.Labels()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, richSendResult{Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "business": true, "labels": labels})
	}))

	mux.HandleFunc("/api/chat-label", auth(func(w http.ResponseWriter, r *http.Request) {
		var req ChatLabelRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		if strings.TrimSpace(req.Recipient) == "" || (strings.TrimSpace(req.Name) == "" && len(req.Remove) == 0) {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: "recipient and name are required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), labelsTimeout)
		defer cancel()
		id, err := applyChatLabel(ctx, client, store, req)
		if errors.Is(err, errNotBusinessAccount) {
			writeJSON(w, http.StatusConflict, richSendResult{Message: err.Error()})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusBadGateway, richSendResult{Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "label_id": id})
	}))
}
