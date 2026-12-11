package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// searchFlowJSON is a trimmed copy of a real bus ticket search Flow: every
// footer runs data_exchange against the business endpoint.
const searchFlowJSON = `{"version":"7.3","data_api_version":"4.0","screens":[
 {"id":"ORIGIN_INPUT","title":"${data.screen_title}","data":{},"layout":{"type":"SingleColumnLayout","children":[
  {"type":"Form","name":"origin_input_form","children":[
   {"type":"TextInput","label":"${data.origin_label}","helper-text":"${data.origin_helper}","name":"origin_input","required":true},
   {"type":"Footer","label":"${data.finish_label}","on-click-action":{"name":"data_exchange","payload":{"origin_input":"${form.origin_input}","kind":"submit-origin"}}}]}]}},
 {"id":"ORIGIN_SELECT","title":"${data.screen_title}","data":{},"layout":{"type":"SingleColumnLayout","children":[
  {"type":"Form","name":"origin_select_form","children":[
   {"type":"RadioButtonsGroup","label":"${data.origin_candidate_label}","name":"origin_candidate","data-source":"${data.origin_candidates}","required":true},
   {"type":"Footer","label":"${data.finish_label}","on-click-action":{"name":"data_exchange","payload":{"origin_candidate":"${form.origin_candidate}","kind":"submit-origin-candidate"}}}]}]}}]}`

// seatFlowJSON is a trimmed copy of a real seat picker Flow: the footer
// completes the Flow locally with the chosen seats.
const seatFlowJSON = `{"version":"7.3","screens":[
 {"id":"SEAT_SCREEN","terminal":true,"title":"${data.title_name}","data":{},"layout":{"type":"SingleColumnLayout","children":[
  {"type":"TextHeading","text":"${data.route}"},
  {"type":"Form","name":"seats_going","children":[
   {"type":"Image","src":"${data.seat_map}"},
   {"type":"ChipsSelector","name":"seat_selected","label":"${data.selector_title}","max-selected-items":"${data.passengers}","data-source":"${data.seat_available}"},
   {"type":"TextInput","name":"hidden_note","label":"x","visible":false},
   {"type":"Footer","label":"${data.continue_button}","on-click-action":{"name":"complete","payload":{"extras":"${form.seat_selected}"}}}]}]}}]}`

const navigateFlowJSON = `{"version":"6.0","screens":[
 {"id":"A","title":"Primeira","layout":{"type":"SingleColumnLayout","children":[
  {"type":"Form","name":"f","children":[
   {"type":"TextInput","name":"nome","label":"Nome","required":true},
   {"type":"Footer","label":"Seguir","on-click-action":{"name":"navigate","next":{"type":"screen","name":"B"},"payload":{"nome":"${form.nome}"}}}]}]}},
 {"id":"B","title":"Oi ${data.nome}","terminal":true,"layout":{"type":"SingleColumnLayout","children":[
  {"type":"Footer","label":"Fim","on-click-action":{"name":"complete","payload":{"nome":"${data.nome}"}}}]}}]}`

func TestResolveFlowValueKeepsTypesForWholeExpressions(t *testing.T) {
	data := map[string]any{"passengers": float64(2), "route": "Fortaleza - Canindé"}
	form := map[string]any{"seat_selected": []any{"15", "16"}}
	if got := resolveFlowValue("${data.passengers}", data, form); got != float64(2) {
		t.Errorf("number lost: %#v", got)
	}
	seats, ok := resolveFlowValue("${form.seat_selected}", data, form).([]any)
	if !ok || len(seats) != 2 || seats[0] != "15" {
		t.Errorf("array lost: %#v", seats)
	}
	if got := resolveFlowValue("Rota: ${data.route}", data, form); got != "Rota: Fortaleza - Canindé" {
		t.Errorf("interpolation: %#v", got)
	}
	if got := resolveFlowValue("${form.missing}", data, form); got != nil {
		t.Errorf("missing value should be nil, got %#v", got)
	}
	nested := resolveFlowValue(map[string]any{"a": []any{"${data.route}"}}, data, form).(map[string]any)
	if nested["a"].([]any)[0] != "Fortaleza - Canindé" {
		t.Errorf("nested: %#v", nested)
	}
}

func TestDescribeFlowScreenListsFieldsOptionsAndButton(t *testing.T) {
	def := mustParseFlow(t, seatFlowJSON)
	data := map[string]any{
		"title_name": "Passageiros", "route": "FORTALEZA - CANINDE", "passengers": float64(1),
		"selector_title": "Assentos", "continue_button": "Continuar",
		"seat_map":       strings.Repeat("A", 5000),
		"seat_available": []any{map[string]any{"id": "15", "title": "15"}, map[string]any{"id": "16", "title": "16", "enabled": false}},
	}
	view, err := describeFlowScreen(def, "SEAT_SCREEN", data)
	if err != nil {
		t.Fatal(err)
	}
	if view.Title != "Passageiros" || !view.Terminal || view.Button != "Continuar" || view.Action != "complete" {
		t.Errorf("header: %+v", view)
	}
	if len(view.Texts) != 1 || view.Texts[0] != "FORTALEZA - CANINDE" {
		t.Errorf("texts: %#v", view.Texts)
	}
	if len(view.Fields) != 1 {
		t.Fatalf("hidden field or image leaked: %+v", view.Fields)
	}
	f := view.Fields[0]
	if f.Name != "seat_selected" || f.Type != "ChipsSelector" || f.MaxSelected != 1 {
		t.Errorf("field: %+v", f)
	}
	if len(f.Options) != 1 || f.Options[0].ID != "15" {
		t.Errorf("disabled option should be dropped: %+v", f.Options)
	}
	if b, _ := json.Marshal(view); strings.Contains(string(b), "AAAAAAAAAA") {
		t.Error("view must not carry the base64 image")
	}
}

func TestDescribeFlowScreenUnknownScreen(t *testing.T) {
	if _, err := describeFlowScreen(mustParseFlow(t, seatFlowJSON), "NOPE", nil); err == nil {
		t.Error("expected error")
	}
}

func TestMissingRequiredFields(t *testing.T) {
	def := mustParseFlow(t, navigateFlowJSON)
	view, _ := describeFlowScreen(def, "A", nil)
	if got := missingRequiredFields(view, map[string]any{}); len(got) != 1 || got[0] != "nome" {
		t.Errorf("got %v", got)
	}
	if got := missingRequiredFields(view, map[string]any{"nome": "Ana"}); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}

func TestInvalidOptionFields(t *testing.T) {
	view := &FlowScreenView{Fields: []FlowField{
		{Name: "poltrona", Type: "RadioButtonsGroup", Options: []FlowOption{{ID: "1"}, {ID: "2"}}},
		{Name: "extras", Type: "CheckboxGroup", Options: []FlowOption{{ID: "a"}, {ID: "b"}}},
		{Name: "nome", Type: "TextInput"},
	}}
	ok := map[string]any{"poltrona": "2", "extras": []any{"a", "b"}, "nome": "Ana"}
	if got := invalidOptionFields(view, ok); len(got) != 0 {
		t.Errorf("got %v", got)
	}
	bad := map[string]any{"poltrona": "9", "extras": []any{"a", "z"}}
	if got := invalidOptionFields(view, bad); len(got) != 2 {
		t.Errorf("got %v", got)
	}
}

// fakeFlowServer plays web.whatsapp.com (flow JSON), graph.whatsapp.com
// (flow metadata + endpoint proxy) and the business endpoint behind it.
type fakeFlowServer struct {
	key       *rsa.PrivateKey
	flows     map[string]string
	exchanges []map[string]any
	jsonPaths []string
	reply     func(req map[string]any) map[string]any
}

func newFakeFlowServer(t *testing.T) (*fakeFlowServer, *httptest.Server) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeFlowServer{key: key, flows: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	oldJSON, oldCatalog, oldExt := flowJSONBaseURL, flowCatalogURL, flowExtensionsURL
	flowJSONBaseURL, flowCatalogURL, flowExtensionsURL = srv.URL+"/flows/json/", srv.URL+"/graphql/catalog", srv.URL+"/graphql/extensions"
	flowDefCache.Range(func(k, _ any) bool { flowDefCache.Delete(k); return true })
	t.Cleanup(func() { flowJSONBaseURL, flowCatalogURL, flowExtensionsURL = oldJSON, oldCatalog, oldExt })
	return f, srv
}

func (f *fakeFlowServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, "/flows/json/"):
		f.jsonPaths = append(f.jsonPaths, r.URL.RequestURI())
		// web.whatsapp.com answers 400 unless the request looks like the
		// same-origin fetch WhatsApp Web makes.
		if r.Header.Get("Sec-Fetch-Site") != "same-origin" || r.Header.Get("Sec-Fetch-Mode") != "cors" || r.Header.Get("Sec-Fetch-Dest") != "empty" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(f.flows[strings.TrimPrefix(r.URL.Path, "/flows/json/")]))
	case r.URL.Path == "/graphql/catalog":
		der, _ := x509.MarshalPKIXPublicKey(&f.key.PublicKey)
		pemKey := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"xwa_extensions_get_flow_data": map[string]any{
			"extensions_flow_data": []any{map[string]any{"flow_id": "f1", "extensions": map[string]any{"metadata": map[string]any{
				"www_proxy_secret": "proxy-secret", "flow_token_signature": "tok-sig"}}}},
			"endpoint_public_key": map[string]any{"key": base64.StdEncoding.EncodeToString(pemKey)},
		}}})
	case r.URL.Path == "/graphql/extensions":
		var body struct {
			Variables map[string]string `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Variables["www_proxy_signature"] != "proxy-secret" {
			http.Error(w, "bad signature", http.StatusForbidden)
			return
		}
		encKey, _ := base64.StdEncoding.DecodeString(body.Variables["encrypted_aes_key"])
		aesKey, err := rsa.DecryptOAEP(sha256.New(), nil, f.key, encKey, nil)
		if err != nil {
			http.Error(w, err.Error(), 421)
			return
		}
		iv, _ := base64.StdEncoding.DecodeString(body.Variables["initial_vector"])
		ct, _ := base64.StdEncoding.DecodeString(body.Variables["encrypted_flow_data"])
		block, _ := aes.NewCipher(aesKey)
		gcm, _ := cipher.NewGCMWithNonceSize(block, len(iv))
		plain, err := gcm.Open(nil, iv, ct, nil)
		if err != nil {
			http.Error(w, err.Error(), 421)
			return
		}
		var req map[string]any
		_ = json.Unmarshal(plain, &req)
		f.exchanges = append(f.exchanges, req)
		out, _ := json.Marshal(f.reply(req))
		flipped := make([]byte, len(iv))
		for i := range iv {
			flipped[i] = ^iv[i]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"xwa_flows_make_flow_endpoint_request": map[string]any{
			"status_code": 200, "body": base64.StdEncoding.EncodeToString(gcm.Seal(nil, flipped, out, nil)),
		}}})
	default:
		http.NotFound(w, r)
	}
}

func TestRunFlowStepDataExchangeReturnsNextScreen(t *testing.T) {
	fake, _ := newFakeFlowServer(t)
	fake.flows["f1"] = searchFlowJSON
	fake.reply = func(req map[string]any) map[string]any {
		return map[string]any{"version": "4.0", "screen": "ORIGIN_SELECT", "data": map[string]any{
			"screen_title": "Pesquisar - Origem", "finish_label": "Pesquisar", "origin_candidate_label": "Selecione",
			"origin_candidates": []any{map[string]any{"id": "2862", "title": "FORTALEZA (ENG. JOÃO TOMÉ)"}},
		}}
	}
	var sent map[string]any
	res, err := runFlowStep(t.Context(), FlowStepRequest{
		BizJID: "558534026060@s.whatsapp.net", FlowID: "f1", FlowToken: "tok", Screen: "ORIGIN_INPUT",
		Form: map[string]any{"origin_input": "Fortaleza"},
	}, func(params map[string]any) error { sent = params; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if sent != nil || res.Completed {
		t.Fatalf("data_exchange to another screen must not complete the Flow: %+v", res)
	}
	got := fake.exchanges[0]
	if got["action"] != "data_exchange" || got["screen"] != "ORIGIN_INPUT" || got["flow_token"] != "tok" || got["version"] != "4.0" {
		t.Errorf("request envelope: %#v", got)
	}
	if got["flow_token_signature"] != "tok-sig" {
		t.Errorf("data API 4.0 must carry flow_token_signature: %#v", got)
	}
	if d := got["data"].(map[string]any); d["origin_input"] != "Fortaleza" || d["kind"] != "submit-origin" {
		t.Errorf("payload: %#v", d)
	}
	if res.Screen == nil || res.Screen.Screen != "ORIGIN_SELECT" || len(res.Screen.Fields) != 1 || res.Screen.Fields[0].Options[0].ID != "2862" {
		t.Errorf("next screen: %+v", res.Screen)
	}
	if res.Data["origin_candidate_label"] != "Selecione" {
		t.Errorf("next screen data must be returned for the following step: %#v", res.Data)
	}
}

func TestRunFlowStepDataExchangeSuccessSendsCompletion(t *testing.T) {
	fake, _ := newFakeFlowServer(t)
	fake.flows["f1"] = searchFlowJSON
	fake.reply = func(map[string]any) map[string]any {
		return map[string]any{"screen": "SUCCESS", "data": map[string]any{"extension_message_response": map[string]any{
			"params": map[string]any{"flow_token": "tok", "trip": "VY4"}}}}
	}
	var sent map[string]any
	res, err := runFlowStep(t.Context(), FlowStepRequest{
		BizJID: "558534026060@s.whatsapp.net", FlowID: "f1", FlowToken: "tok", Screen: "ORIGIN_INPUT",
		Form: map[string]any{"origin_input": "Fortaleza"},
	}, func(params map[string]any) error { sent = params; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !res.Completed || sent["trip"] != "VY4" {
		t.Errorf("completion not sent: %+v %#v", res, sent)
	}
}

func TestRunFlowStepDataExchangeErrorMessageStaysOnScreen(t *testing.T) {
	fake, _ := newFakeFlowServer(t)
	fake.flows["f1"] = searchFlowJSON
	fake.reply = func(map[string]any) map[string]any {
		return map[string]any{"screen": "ORIGIN_INPUT", "data": map[string]any{"error_message": "Cidade não encontrada"}}
	}
	res, err := runFlowStep(t.Context(), FlowStepRequest{
		BizJID: "5585@s.whatsapp.net", FlowID: "f1", FlowToken: "tok", Screen: "ORIGIN_INPUT",
		Form: map[string]any{"origin_input": "Xyz"},
	}, func(map[string]any) error { t.Error("must not send"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if res.ErrorMessage != "Cidade não encontrada" || res.Screen.Screen != "ORIGIN_INPUT" {
		t.Errorf("got %+v", res)
	}
}

func TestRunFlowStepCompleteSendsPayloadWithoutNetworkExchange(t *testing.T) {
	fake, _ := newFakeFlowServer(t)
	fake.flows["seat"] = seatFlowJSON
	var sent map[string]any
	res, err := runFlowStep(t.Context(), FlowStepRequest{
		BizJID: "5585@s.whatsapp.net", FlowID: "seat", FlowToken: "4722658,3424103,SeatChoice,going,0", Screen: "SEAT_SCREEN",
		Data: map[string]any{"passengers": float64(1)},
		Form: map[string]any{"seat_selected": []any{"15"}},
	}, func(params map[string]any) error { sent = params; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !res.Completed || len(fake.exchanges) != 0 {
		t.Fatalf("got %+v, exchanges %d", res, len(fake.exchanges))
	}
	if seats, _ := sent["extras"].([]any); len(seats) != 1 || seats[0] != "15" {
		t.Errorf("payload: %#v", sent)
	}
}

func TestRunFlowStepNavigateMovesLocally(t *testing.T) {
	fake, _ := newFakeFlowServer(t)
	fake.flows["nav"] = navigateFlowJSON
	res, err := runFlowStep(t.Context(), FlowStepRequest{
		BizJID: "5585@s.whatsapp.net", FlowID: "nav", FlowToken: "tok", Screen: "A",
		Form: map[string]any{"nome": "Ana"},
	}, func(map[string]any) error { t.Error("must not send"); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if res.Completed || res.Screen.Screen != "B" || res.Screen.Title != "Oi Ana" || res.Data["nome"] != "Ana" {
		t.Errorf("got %+v", res)
	}
}

func TestRunFlowStepRejectsMissingRequiredField(t *testing.T) {
	fake, _ := newFakeFlowServer(t)
	fake.flows["nav"] = navigateFlowJSON
	_, err := runFlowStep(t.Context(), FlowStepRequest{BizJID: "5585@s.whatsapp.net", FlowID: "nav", FlowToken: "tok", Screen: "A"},
		func(map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "nome") {
		t.Errorf("got %v", err)
	}
}

func TestOpenFlowWithoutScreenRunsInit(t *testing.T) {
	fake, _ := newFakeFlowServer(t)
	fake.flows["f1"] = searchFlowJSON
	fake.reply = func(req map[string]any) map[string]any {
		return map[string]any{"screen": "ORIGIN_INPUT", "data": map[string]any{"origin_label": "PARTIDA"}}
	}
	res, err := openFlow(t.Context(), FlowStepRequest{BizJID: "5585@s.whatsapp.net", FlowID: "f1", FlowToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if fake.exchanges[0]["action"] != "INIT" {
		t.Errorf("expected INIT, got %#v", fake.exchanges[0])
	}
	if res.Screen.Screen != "ORIGIN_INPUT" || res.Screen.Fields[0].Label != "PARTIDA" {
		t.Errorf("got %+v", res.Screen)
	}
}

func TestOpenFlowWithScreenUsesGivenData(t *testing.T) {
	fake, _ := newFakeFlowServer(t)
	fake.flows["seat"] = seatFlowJSON
	res, err := openFlow(t.Context(), FlowStepRequest{
		BizJID: "5585@s.whatsapp.net", FlowID: "seat", FlowToken: "tok", Screen: "SEAT_SCREEN",
		Data: map[string]any{"route": "FORTALEZA - CANINDE", "continue_button": "Continuar"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.exchanges) != 0 || res.Screen.Button != "Continuar" || res.Screen.Texts[0] != "FORTALEZA - CANINDE" {
		t.Errorf("got %+v", res.Screen)
	}
}

func TestFlowIDMustBeAnIdentifier(t *testing.T) {
	fake, _ := newFakeFlowServer(t)
	fake.flows["seat"] = seatFlowJSON
	for _, bad := range []string{"../../api", "1?x=1", "a/b", ""} {
		if _, err := openFlow(t.Context(), FlowStepRequest{BizJID: "5585@c.us", FlowID: bad, FlowToken: "tok", Screen: "SEAT_SCREEN"}); err == nil {
			t.Errorf("flow_id %q should be rejected", bad)
		}
	}
	if len(fake.jsonPaths) != 0 {
		t.Errorf("invalid flow_id must not reach the network: %v", fake.jsonPaths)
	}
	if _, err := openFlow(t.Context(), FlowStepRequest{BizJID: "5585@c.us", FlowID: "seat", FlowToken: "tok", Screen: "SEAT_SCREEN"}); err != nil {
		t.Errorf("valid flow_id rejected: %v", err)
	}
}

func TestFlowBizJIDUsesPhoneForm(t *testing.T) {
	if got := flowBizJID("558534026060@s.whatsapp.net"); got != "558534026060@c.us" {
		t.Errorf("got %q", got)
	}
}

func TestDescribeFlowButtonOmitsLongValues(t *testing.T) {
	got := describeFlowButton(1, map[string]any{
		"flow_cta": "CLIQUE AQUI", "flow_id": "f1", "flow_token": "tok",
		"flow_action_payload": map[string]any{"screen": "SEAT_SCREEN", "data": map[string]any{"seat_map": strings.Repeat("A", 3000), "route": "X"}},
	})
	if strings.Contains(got, "AAAAAAAAAA") || !strings.Contains(got, `"route":"X"`) {
		t.Errorf("got %q", got)
	}
	if !strings.Contains(got, "open_flow") {
		t.Errorf("hint should point to open_flow: %q", got)
	}
}

func mustParseFlow(t *testing.T, raw string) *flowDefinition {
	t.Helper()
	var def flowDefinition
	if err := json.Unmarshal([]byte(raw), &def); err != nil {
		t.Fatal(err)
	}
	return &def
}
