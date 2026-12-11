package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Opening and answering a WhatsApp Flow the way WhatsApp Web does it
// (WAWebGalaxyFlowsData, WAWebGalaxyFlowsDrawerGetFlowDataQuery,
// WAFlowsDataChannelRequest, WAFlowsPreviewEncryptionHelper):
//
//  1. GET  web.whatsapp.com/flows/json/<flow_id>          -> screens and components
//  2. POST graph.whatsapp.com/graphql/catalog             -> endpoint public key + www_proxy_secret
//  3. POST graph.whatsapp.com/graphql/extensions          -> data_exchange with the business,
//     body encrypted with AES-128-GCM, key wrapped with RSA-OAEP-SHA256,
//     reply encrypted with the same key and the bit-flipped IV.
//  4. When the Flow completes, the answer goes back to the chat as a
//     native-flow response message (buildFlowReply).
//
// These are the public app tokens WhatsApp Web itself ships in its bundle.
var (
	flowJSONBaseURL   = "https://web.whatsapp.com/flows/json/"
	flowCatalogURL    = "https://graph.whatsapp.com/graphql/catalog"
	flowExtensionsURL = "https://graph.whatsapp.com/graphql/extensions"
)

const (
	flowCatalogAccessToken    = "WA|787118555984857|7bb1544a3599aa180ac9a3f7688ba243"
	flowExtensionsAccessToken = "WA|471011608249857|4b543e9203c0b420cb5617b71ff0b80a"
	flowEndpointRequestDocID  = "28825704700443556"
	flowBrowserUserAgent      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
)

var flowHTTPClient = &http.Client{Timeout: 30 * time.Second}

// flowDefCache keeps Flow JSON per flow id; a published Flow does not change
// under the same id.
var flowDefCache sync.Map

type flowDefinition struct {
	Version        string       `json:"version"`
	DataAPIVersion string       `json:"data_api_version"`
	Screens        []flowScreen `json:"screens"`
}

type flowScreen struct {
	ID       string         `json:"id"`
	Title    string         `json:"title"`
	Terminal bool           `json:"terminal"`
	Layout   map[string]any `json:"layout"`
}

func (d *flowDefinition) screen(id string) (*flowScreen, error) {
	for i := range d.Screens {
		if d.Screens[i].ID == id {
			return &d.Screens[i], nil
		}
	}
	return nil, fmt.Errorf("screen %q not found in this Flow", id)
}

// FlowStepRequest is the body of /api/flow/open and /api/flow/submit.
type FlowStepRequest struct {
	Recipient string         `json:"recipient"`
	FlowID    string         `json:"flow_id"`
	FlowToken string         `json:"flow_token"`
	Screen    string         `json:"screen"`
	Data      map[string]any `json:"data"`
	Form      map[string]any `json:"form"`
	MessageID string         `json:"message_id"`
	SenderJID string         `json:"sender_jid"`
	// BizJID is filled by the handler (phone form of Recipient).
	BizJID string `json:"-"`
}

// FlowStepResult is what the caller needs to fill the next screen, or the
// confirmation that the Flow was submitted to the chat.
type FlowStepResult struct {
	Completed    bool            `json:"completed"`
	Screen       *FlowScreenView `json:"screen,omitempty"`
	Data         map[string]any  `json:"data,omitempty"`
	ErrorMessage string          `json:"error_message,omitempty"`
}

type FlowScreenView struct {
	Screen   string      `json:"screen"`
	Title    string      `json:"title,omitempty"`
	Terminal bool        `json:"terminal"`
	Texts    []string    `json:"texts,omitempty"`
	Fields   []FlowField `json:"fields"`
	Button   string      `json:"button,omitempty"`
	Action   string      `json:"action,omitempty"`

	action map[string]any
}

type FlowField struct {
	Name        string       `json:"name"`
	Type        string       `json:"type"`
	Label       string       `json:"label,omitempty"`
	Helper      string       `json:"helper,omitempty"`
	Required    bool         `json:"required"`
	MaxSelected int          `json:"max_selected,omitempty"`
	MinDate     string       `json:"min_date,omitempty"`
	MaxDate     string       `json:"max_date,omitempty"`
	Options     []FlowOption `json:"options,omitempty"`
}

type FlowOption struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
}

var flowInputTypes = map[string]bool{
	"TextInput": true, "TextArea": true, "RadioButtonsGroup": true, "CheckboxGroup": true,
	"Dropdown": true, "ChipsSelector": true, "DatePicker": true, "CalendarPicker": true, "OptIn": true,
}

var flowTextTypes = map[string]bool{"TextHeading": true, "TextSubheading": true, "TextBody": true, "TextCaption": true}

var flowExprRe = regexp.MustCompile(`\$\{(data|form)\.([A-Za-z0-9_.]+)\}`)

// resolveFlowValue replaces ${data.x} / ${form.x} the way the Flow runtime
// does: a string that is exactly one expression keeps the value's type
// (arrays for ChipsSelector, numbers), anything else is interpolated.
func resolveFlowValue(v any, data, form map[string]any) any {
	switch t := v.(type) {
	case string:
		if m := flowExprRe.FindStringSubmatch(t); m != nil && m[0] == t {
			return lookupFlowPath(m[1], m[2], data, form)
		}
		return flowExprRe.ReplaceAllStringFunc(t, func(expr string) string {
			m := flowExprRe.FindStringSubmatch(expr)
			val := lookupFlowPath(m[1], m[2], data, form)
			if val == nil {
				return ""
			}
			return fmt.Sprint(val)
		})
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = resolveFlowValue(val, data, form)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = resolveFlowValue(val, data, form)
		}
		return out
	}
	return v
}

func lookupFlowPath(scope, path string, data, form map[string]any) any {
	var cur any = data
	if scope == "form" {
		cur = form
	}
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[part]
	}
	return cur
}

func flowString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return fmt.Sprint(t)
	}
	return ""
}

func flowBool(v any) (bool, bool) {
	b, ok := v.(bool)
	return b, ok
}

// describeFlowScreen renders a screen with its data applied: the texts, the
// inputs the user has to fill (with their options) and the footer button.
// Images are left out on purpose (they are base64 blobs).
func describeFlowScreen(def *flowDefinition, screenID string, data map[string]any) (*FlowScreenView, error) {
	sc, err := def.screen(screenID)
	if err != nil {
		return nil, err
	}
	if data == nil {
		data = map[string]any{}
	}
	view := &FlowScreenView{
		Screen:   sc.ID,
		Title:    flowString(resolveFlowValue(sc.Title, data, nil)),
		Terminal: sc.Terminal,
		Fields:   []FlowField{},
	}
	walkFlowComponents(sc.Layout["children"], data, view)
	return view, nil
}

func walkFlowComponents(children any, data map[string]any, view *FlowScreenView) {
	list, _ := children.([]any)
	for _, c := range list {
		comp, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if visible, ok := flowBool(resolveFlowValue(comp["visible"], data, nil)); ok && !visible {
			continue
		}
		typ := flowString(comp["type"])
		get := func(k string) string { return flowString(resolveFlowValue(comp[k], data, nil)) }
		switch {
		case typ == "Form":
			walkFlowComponents(comp["children"], data, view)
		case typ == "If":
			walkFlowComponents(comp["then"], data, view)
			walkFlowComponents(comp["else"], data, view)
		case flowTextTypes[typ]:
			if s := get("text"); s != "" {
				view.Texts = append(view.Texts, s)
			}
		case typ == "Footer":
			view.Button = get("label")
			if action, ok := comp["on-click-action"].(map[string]any); ok {
				view.action = action
				view.Action = flowString(action["name"])
			}
		case flowInputTypes[typ]:
			view.Fields = append(view.Fields, describeFlowField(typ, comp, data))
		}
	}
}

func describeFlowField(typ string, comp, data map[string]any) FlowField {
	get := func(k string) string { return flowString(resolveFlowValue(comp[k], data, nil)) }
	f := FlowField{
		Name: flowString(comp["name"]), Type: typ, Label: get("label"), Helper: get("helper-text"),
		MinDate: get("min-date"), MaxDate: get("max-date"),
	}
	if req, ok := flowBool(resolveFlowValue(comp["required"], data, nil)); ok {
		f.Required = req
	}
	if n, ok := resolveFlowValue(comp["max-selected-items"], data, nil).(float64); ok {
		f.MaxSelected = int(n)
	}
	if src, ok := resolveFlowValue(comp["data-source"], data, nil).([]any); ok {
		for _, o := range src {
			om, ok := o.(map[string]any)
			if !ok {
				continue
			}
			if enabled, ok := flowBool(om["enabled"]); ok && !enabled {
				continue
			}
			f.Options = append(f.Options, FlowOption{ID: flowString(om["id"]), Title: flowString(om["title"]), Description: flowString(om["description"])})
		}
	}
	return f
}

func missingRequiredFields(view *FlowScreenView, form map[string]any) []string {
	var missing []string
	for _, f := range view.Fields {
		if !f.Required {
			continue
		}
		v, ok := form[f.Name]
		if !ok || v == nil || v == "" {
			missing = append(missing, f.Name)
		} else if arr, isArr := v.([]any); isArr && len(arr) == 0 {
			missing = append(missing, f.Name)
		}
	}
	return missing
}

// invalidOptionFields lists fields whose value is not one of the option ids
// the screen offers, so a typo is caught before anything goes to the business.
func invalidOptionFields(view *FlowScreenView, form map[string]any) []string {
	var invalid []string
	for _, f := range view.Fields {
		v, ok := form[f.Name]
		if !ok || v == nil || len(f.Options) == 0 {
			continue
		}
		allowed := make(map[string]bool, len(f.Options))
		for _, o := range f.Options {
			allowed[o.ID] = true
		}
		values := []any{v}
		if arr, isArr := v.([]any); isArr {
			values = arr
		}
		for _, item := range values {
			if !allowed[flowString(item)] {
				invalid = append(invalid, f.Name)
				break
			}
		}
	}
	return invalid
}

// flowBizJID is the business id in the form WhatsApp Web sends it.
func flowBizJID(jid string) string {
	return strings.Replace(jid, "@s.whatsapp.net", "@c.us", 1)
}

func flowHTTPDo(ctx context.Context, method, url string, body any) ([]byte, int, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", flowBrowserUserAgent)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	} else {
		// web.whatsapp.com only serves /flows/json to its own same-origin fetch.
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Sec-Fetch-Dest", "empty")
		req.Header.Set("Referer", "https://web.whatsapp.com/")
	}
	resp, err := flowHTTPClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	return b, resp.StatusCode, err
}

var flowIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func fetchFlowDefinition(ctx context.Context, flowID string) (*flowDefinition, error) {
	if !flowIDRe.MatchString(flowID) {
		return nil, fmt.Errorf("invalid flow_id %q", flowID)
	}
	if v, ok := flowDefCache.Load(flowID); ok {
		return v.(*flowDefinition), nil
	}
	b, status, err := flowHTTPDo(ctx, http.MethodGet, flowJSONBaseURL+flowID, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching Flow JSON: %w", err)
	}
	var def flowDefinition
	if status != http.StatusOK || json.Unmarshal(b, &def) != nil || len(def.Screens) == 0 {
		return nil, fmt.Errorf("fetching Flow JSON: HTTP %d, not a Flow definition", status)
	}
	flowDefCache.Store(flowID, &def)
	return &def, nil
}

type flowEndpointMeta struct {
	publicKey          *rsa.PublicKey
	wwwProxySecret     string
	flowTokenSignature string
}

func fetchFlowEndpointMeta(ctx context.Context, bizJID, flowID string) (*flowEndpointMeta, error) {
	b, status, err := flowHTTPDo(ctx, http.MethodPost, flowCatalogURL, map[string]any{
		"access_token": flowCatalogAccessToken,
		"doc_id":       flowDataQueryID,
		"variables":    map[string]any{"request": map[string]any{"extensions": map[string]any{"biz_jid": bizJID, "flow_id": flowID}}},
	})
	if err != nil {
		return nil, fmt.Errorf("fetching Flow metadata: %w", err)
	}
	var resp struct {
		Data struct {
			Root struct {
				Flows []struct {
					FlowID     string `json:"flow_id"`
					Extensions struct {
						Metadata struct {
							WWWProxySecret     string `json:"www_proxy_secret"`
							FlowTokenSignature string `json:"flow_token_signature"`
						} `json:"metadata"`
					} `json:"extensions"`
				} `json:"extensions_flow_data"`
				PublicKey struct {
					Key string `json:"key"`
				} `json:"endpoint_public_key"`
			} `json:"xwa_extensions_get_flow_data"`
		} `json:"data"`
	}
	if status != http.StatusOK || json.Unmarshal(b, &resp) != nil || len(resp.Data.Root.Flows) == 0 {
		return nil, fmt.Errorf("fetching Flow metadata: HTTP %d: %s", status, truncateForError(b))
	}
	pemBytes, err := base64.StdEncoding.DecodeString(resp.Data.Root.PublicKey.Key)
	if err != nil {
		return nil, fmt.Errorf("Flow endpoint public key: %w", err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("Flow endpoint public key is not PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("Flow endpoint public key: %w", err)
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("Flow endpoint public key is not RSA")
	}
	md := resp.Data.Root.Flows[0].Extensions.Metadata
	return &flowEndpointMeta{publicKey: rsaPub, wwwProxySecret: md.WWWProxySecret, flowTokenSignature: md.FlowTokenSignature}, nil
}

func truncateForError(b []byte) string {
	if len(b) > 300 {
		return string(b[:300]) + "…"
	}
	return string(b)
}

type flowEndpointResponse struct {
	Screen string         `json:"screen"`
	Data   map[string]any `json:"data"`
}

// exchangeFlowData sends one encrypted request to the business endpoint
// through WhatsApp's proxy and returns the decrypted answer.
func exchangeFlowData(ctx context.Context, req FlowStepRequest, def *flowDefinition, action string, data map[string]any) (*flowEndpointResponse, error) {
	meta, err := fetchFlowEndpointMeta(ctx, req.BizJID, req.FlowID)
	if err != nil {
		return nil, err
	}
	version := def.DataAPIVersion
	if version == "" {
		version = "3.0"
	}
	envelope := map[string]any{"version": version, "action": action, "flow_token": req.FlowToken}
	if req.Screen != "" {
		envelope["screen"] = req.Screen
	}
	if data != nil {
		envelope["data"] = data
	}
	if version == "4.0" && meta.flowTokenSignature != "" {
		envelope["flow_token_signature"] = meta.flowTokenSignature
	}
	plain, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	key := make([]byte, 16)
	iv := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		return nil, err
	}
	encKey, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, meta.publicKey, key, nil)
	if err != nil {
		return nil, err
	}
	b, status, err := flowHTTPDo(ctx, http.MethodPost, flowExtensionsURL, map[string]any{
		"access_token": flowExtensionsAccessToken,
		"doc_id":       flowEndpointRequestDocID,
		"variables": map[string]any{
			"encrypted_flow_data": base64.StdEncoding.EncodeToString(gcm.Seal(nil, iv, plain, nil)),
			"encrypted_aes_key":   base64.StdEncoding.EncodeToString(encKey),
			"initial_vector":      base64.StdEncoding.EncodeToString(iv),
			"flow_or_version_id":  req.FlowID,
			"www_proxy_signature": meta.wwwProxySecret,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("Flow data exchange: %w", err)
	}
	var resp struct {
		Data struct {
			Endpoint *struct {
				StatusCode int    `json:"status_code"`
				Body       string `json:"body"`
			} `json:"xwa_flows_make_flow_endpoint_request"`
		} `json:"data"`
	}
	if status != http.StatusOK || json.Unmarshal(b, &resp) != nil || resp.Data.Endpoint == nil {
		return nil, fmt.Errorf("Flow data exchange: HTTP %d: %s", status, truncateForError(b))
	}
	if resp.Data.Endpoint.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("business endpoint answered %d (427 means the flow_token expired: ask the business for a new form)", resp.Data.Endpoint.StatusCode)
	}
	raw, err := base64.StdEncoding.DecodeString(resp.Data.Endpoint.Body)
	if err != nil {
		return nil, fmt.Errorf("Flow data exchange body: %w", err)
	}
	flipped := make([]byte, len(iv))
	for i := range iv {
		flipped[i] = ^iv[i]
	}
	out, err := gcm.Open(nil, flipped, raw, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypting Flow data exchange answer: %w", err)
	}
	var er flowEndpointResponse
	if err := json.Unmarshal(out, &er); err != nil || er.Screen == "" {
		return nil, fmt.Errorf("unexpected Flow data exchange answer: %s", truncateForError(out))
	}
	return &er, nil
}

// screenResult turns an endpoint (or navigate) answer into the next screen.
func screenResult(def *flowDefinition, screen string, data map[string]any) (*FlowStepResult, error) {
	view, err := describeFlowScreen(def, screen, data)
	if err != nil {
		return nil, err
	}
	res := &FlowStepResult{Screen: view, Data: data}
	if msg := flowString(data["error_message"]); msg != "" {
		res.ErrorMessage = msg
	}
	return res, nil
}

// openFlow shows the screen the Flow message points to. Without a screen,
// the business decides the first screen through an INIT data exchange.
func openFlow(ctx context.Context, req FlowStepRequest) (*FlowStepResult, error) {
	def, err := fetchFlowDefinition(ctx, req.FlowID)
	if err != nil {
		return nil, err
	}
	if req.Screen != "" {
		return screenResult(def, req.Screen, req.Data)
	}
	if def.DataAPIVersion == "" {
		return screenResult(def, def.Screens[0].ID, req.Data)
	}
	resp, err := exchangeFlowData(ctx, req, def, "INIT", nil)
	if err != nil {
		return nil, err
	}
	return screenResult(def, resp.Screen, resp.Data)
}

// runFlowStep fills the current screen and presses its footer button:
// navigate moves to the next screen locally, data_exchange asks the business
// for the next screen, complete (or the business answering SUCCESS) sends
// the Flow response to the chat through send.
func runFlowStep(ctx context.Context, req FlowStepRequest, send func(params map[string]any) error) (*FlowStepResult, error) {
	def, err := fetchFlowDefinition(ctx, req.FlowID)
	if err != nil {
		return nil, err
	}
	if req.Screen == "" {
		return nil, fmt.Errorf("screen is required (use the screen returned by open_flow)")
	}
	view, err := describeFlowScreen(def, req.Screen, req.Data)
	if err != nil {
		return nil, err
	}
	if missing := missingRequiredFields(view, req.Form); len(missing) > 0 {
		return nil, fmt.Errorf("required fields missing: %s", strings.Join(missing, ", "))
	}
	if invalid := invalidOptionFields(view, req.Form); len(invalid) > 0 {
		return nil, fmt.Errorf("values not among the offered options: %s", strings.Join(invalid, ", "))
	}
	if view.action == nil {
		return nil, fmt.Errorf("screen %s has no button to press", req.Screen)
	}
	data := req.Data
	if data == nil {
		data = map[string]any{}
	}
	payload, _ := resolveFlowValue(view.action["payload"], data, req.Form).(map[string]any)
	if payload == nil {
		payload = map[string]any{}
	}
	switch view.Action {
	case "navigate":
		next, _ := view.action["next"].(map[string]any)
		name := flowString(next["name"])
		if name == "" {
			return nil, fmt.Errorf("navigate action without a next screen")
		}
		return screenResult(def, name, payload)
	case "complete":
		if err := send(payload); err != nil {
			return nil, err
		}
		return &FlowStepResult{Completed: true}, nil
	case "data_exchange":
		resp, err := exchangeFlowData(ctx, req, def, "data_exchange", payload)
		if err != nil {
			return nil, err
		}
		if resp.Screen == "SUCCESS" {
			ext, _ := resp.Data["extension_message_response"].(map[string]any)
			params, _ := ext["params"].(map[string]any)
			if params == nil {
				params = map[string]any{}
			}
			if err := send(params); err != nil {
				return nil, err
			}
			return &FlowStepResult{Completed: true}, nil
		}
		return screenResult(def, resp.Screen, resp.Data)
	default:
		return nil, fmt.Errorf("action %q is not supported yet", view.Action)
	}
}
