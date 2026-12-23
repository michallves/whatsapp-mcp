package main

import (
	"encoding/json"
	"testing"
)

func orderPixSample(t *testing.T) OrderPixRequest {
	code, err := buildPixBRCode("a@b.com", "Loja", "FORTALEZA", "PED1", 11498)
	if err != nil {
		t.Fatal(err)
	}
	return OrderPixRequest{ReferenceID: "PED1", Text: "Pedido", Code: code, Key: "a@b.com", KeyType: "email", MerchantName: "Loja",
		TotalCents: 11498, Items: []OrderPixItem{{Name: "Buquê", Quantity: 1, AmountCents: 10999}, {Name: "Entrega", Quantity: 1, AmountCents: 499}}}
}

func TestOrderPixCard(t *testing.T) {
	req := orderPixSample(t)
	keyType, err := validateOrderPix(&req)
	if err != nil || keyType != "EMAIL" {
		t.Fatalf("got %q %v", keyType, err)
	}
	msg, nodes := buildOrderPix(req, keyType)
	button := msg.GetInteractiveMessage().GetNativeFlowMessage().GetButtons()[0]
	if button.GetName() != "review_and_pay" || nodes[0].Attrs["native_flow_name"] != "order_details" {
		t.Fatalf("unexpected card %v %v", button, nodes)
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(button.GetButtonParamsJSON()), &params); err != nil {
		t.Fatal(err)
	}
	pix := params["payment_settings"].([]any)[0].(map[string]any)["pix_dynamic_code"].(map[string]any)
	if pix["code"] != req.Code || len(params["order"].(map[string]any)["items"].([]any)) != 2 {
		t.Fatalf("bad params %v", params)
	}
}

func TestOrderPixRefusesWrongCharge(t *testing.T) {
	for name, change := range map[string]func(*OrderPixRequest){
		"sum":       func(r *OrderPixRequest) { r.Items[1].AmountCents = 500 },
		"amount":    func(r *OrderPixRequest) { r.TotalCents, r.Items[1].AmountCents = 11499, 500 },
		"code":      func(r *OrderPixRequest) { r.Code = r.Code[:len(r.Code)-1] + "!" },
		"reference": func(r *OrderPixRequest) { r.ReferenceID = "PED-1" },
		"no items":  func(r *OrderPixRequest) { r.Items = nil },
	} {
		req := orderPixSample(t)
		change(&req)
		if _, err := validateOrderPix(&req); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
}

func TestOrderPixBuildsTheCodeFromTheCity(t *testing.T) {
	req := orderPixSample(t)
	want := req.Code
	req.Code, req.City = "", "FORTALEZA"
	if _, err := validateOrderPix(&req); err != nil || req.Code != want {
		t.Fatalf("got %q want %q (%v)", req.Code, want, err)
	}
}

func TestOrderPixFlowType(t *testing.T) {
	for input, want := range map[string]any{"": nil, "appswitch": "APPSWITCH", "COPYPASTE": "COPYPASTE"} {
		req := orderPixSample(t)
		req.FlowType = input
		keyType, err := validateOrderPix(&req)
		if err != nil {
			t.Fatal(err)
		}
		var params map[string]any
		if err := json.Unmarshal([]byte(orderPixParams(req, keyType)), &params); err != nil {
			t.Fatal(err)
		}
		pix := params["payment_settings"].([]any)[0].(map[string]any)["pix_dynamic_code"].(map[string]any)
		if pix["flow_type"] != want {
			t.Fatalf("%q: got %v, want %v", input, pix["flow_type"], want)
		}
	}
	req := orderPixSample(t)
	req.FlowType = "OTHER"
	if _, err := validateOrderPix(&req); err == nil {
		t.Fatal("unknown flow_type must be refused")
	}
}
