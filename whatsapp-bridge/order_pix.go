package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

const maxOrderPixItems = 30

var orderPixReference = regexp.MustCompile(`^[A-Za-z0-9]{1,25}$`)

type OrderPixItem struct {
	Name        string `json:"name"`
	Quantity    int64  `json:"quantity"`
	AmountCents int64  `json:"amount_cents"`
}

// OrderPixRequest is a Pix charge with the order summary. Code is a full BR Code
// ("copia e cola") that already carries the amount: it is what the card copies.
type OrderPixRequest struct {
	Recipient    string         `json:"recipient"`
	ReferenceID  string         `json:"reference_id"`
	Text         string         `json:"text"`
	Code         string         `json:"code"`
	Key          string         `json:"key"`
	KeyType      string         `json:"key_type"`
	MerchantName string         `json:"merchant_name"`
	City         string         `json:"city,omitempty"`
	TotalCents   int64          `json:"total_cents"`
	Items        []OrderPixItem `json:"items"`
	// FlowType APPSWITCH offers "Pay with Pix", which opens the buyer's bank app.
	// Buyers who cannot use it get the copy button from the same message.
	FlowType string `json:"flow_type"`
}

func validateOrderPix(req *OrderPixRequest) (string, error) {
	req.Key = strings.TrimSpace(req.Key)
	req.Code = strings.TrimSpace(req.Code)
	req.MerchantName = strings.TrimSpace(req.MerchantName)
	req.Text = strings.TrimSpace(req.Text)
	if req.Key == "" || req.MerchantName == "" || req.Text == "" {
		return "", fmt.Errorf("key, merchant_name and text are required")
	}
	req.FlowType = strings.ToUpper(strings.TrimSpace(req.FlowType))
	if req.FlowType != "" && req.FlowType != "APPSWITCH" && req.FlowType != "COPYPASTE" {
		return "", fmt.Errorf("flow_type must be APPSWITCH or COPYPASTE")
	}
	if !orderPixReference.MatchString(req.ReferenceID) {
		return "", fmt.Errorf("reference_id must have 1 to 25 letters or digits")
	}
	if req.Code == "" && req.City != "" {
		code, err := buildPixBRCode(req.Key, req.MerchantName, req.City, req.ReferenceID, req.TotalCents)
		if err != nil {
			return "", err
		}
		req.Code = code
	}
	if !validBRCode(req.Code) {
		return "", fmt.Errorf("code is not a valid BR Code")
	}
	if !strings.Contains(req.Code, emvField("54", fmt.Sprintf("%d.%02d", req.TotalCents/100, req.TotalCents%100))) {
		return "", fmt.Errorf("code amount does not match total_cents")
	}
	if req.TotalCents <= 0 || len(req.Items) == 0 || len(req.Items) > maxOrderPixItems {
		return "", fmt.Errorf("total_cents and 1 to %d items are required", maxOrderPixItems)
	}
	var sum int64
	for i := range req.Items {
		it := &req.Items[i]
		it.Name = strings.TrimSpace(it.Name)
		if it.Name == "" || it.Quantity < 1 || it.AmountCents < 0 {
			return "", fmt.Errorf("each item needs name, quantity and amount_cents")
		}
		sum += it.Quantity * it.AmountCents
	}
	if sum != req.TotalCents {
		return "", fmt.Errorf("items do not add up to total_cents")
	}
	return normalizePixKeyType(req.KeyType)
}

func validBRCode(code string) bool {
	if len(code) < 30 || !strings.HasPrefix(code, "000201") || code[len(code)-8:len(code)-4] != "6304" {
		return false
	}
	return fmt.Sprintf("%04X", crc16CCITT(code[:len(code)-4])) == code[len(code)-4:]
}

func orderPixParams(req OrderPixRequest, keyType string) string {
	money := func(cents int64) map[string]int64 { return map[string]int64{"value": cents, "offset": 100} }
	items := make([]map[string]any, 0, len(req.Items))
	for i, it := range req.Items {
		items = append(items, map[string]any{
			"retailer_id": fmt.Sprintf("%s%d", req.ReferenceID, i+1),
			"name":        it.Name, "amount": money(it.AmountCents), "quantity": it.Quantity,
		})
	}
	pix := map[string]string{
		"code": req.Code, "merchant_name": req.MerchantName, "key": req.Key, "key_type": keyType,
	}
	if req.FlowType != "" {
		pix["flow_type"] = req.FlowType
	}
	raw, _ := json.Marshal(map[string]any{
		"reference_id": req.ReferenceID,
		"type":         "physical-goods",
		"payment_type": "br",
		"currency":     "BRL",
		"total_amount": money(req.TotalCents),
		"payment_settings": []map[string]any{{
			"type":             "pix_dynamic_code",
			"pix_dynamic_code": pix,
		}},
		"order": map[string]any{
			"status": "pending", "order_type": "ORDER", "subtotal": money(req.TotalCents), "items": items,
		},
		"share_payment_status": false,
	})
	return string(raw)
}

// buildOrderPix uses the review_and_pay button. The biz node must name the flow
// "order_details": WhatsApp refuses or silently drops the message with any other name.
func buildOrderPix(req OrderPixRequest, keyType string) (*waE2E.Message, []waBinary.Node) {
	msg := &waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: proto.String(req.Text)},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{
			Buttons: []*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{{
				Name:             proto.String("review_and_pay"),
				ButtonParamsJSON: proto.String(orderPixParams(req, keyType)),
			}},
			MessageVersion: proto.Int32(1),
		}},
	}}
	return msg, []waBinary.Node{{Tag: "biz", Attrs: waBinary.Attrs{"native_flow_name": "order_details"}}}
}

func registerOrderPixEndpoint(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, store *MessageStore) {
	mux.HandleFunc("/api/send-order-pix", auth(func(w http.ResponseWriter, r *http.Request) {
		var req OrderPixRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		keyType, err := validateOrderPix(&req)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: err.Error()})
			return
		}
		msg, nodes := buildOrderPix(req, keyType)
		sent, err := sendRichMessage(client, store, req.Recipient, msg, req.Text, "pix", whatsmeow.SendRequestExtra{AdditionalNodes: &nodes})
		writeRich(w, sent, err, "order pix")
	}))
}
