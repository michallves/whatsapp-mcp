package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

const maxFlowDataChars = 4000

// describeFlowButton renders a WhatsApp Flow button with what is needed to
// answer it without the phone: flow id, token, first screen and the data the
// business sent for that screen (often the options themselves).
func describeFlowButton(n int, p map[string]any) string {
	str := func(m map[string]any, k string) string {
		switch v := m[k].(type) {
		case string:
			return v
		case float64:
			return fmt.Sprintf("%v", v)
		}
		return ""
	}
	parts := []string{fmt.Sprintf("[Flow %d] %s", n, str(p, "flow_cta"))}
	for _, kv := range [][2]string{
		{"flow_id", str(p, "flow_id")},
		{"flow_token", str(p, "flow_token")},
		{"mode", str(p, "mode")},
		{"ação", str(p, "flow_action")},
		{"versão", str(p, "flow_message_version")},
	} {
		if kv[1] != "" {
			parts = append(parts, kv[0]+"="+kv[1])
		}
	}
	lines := []string{strings.Join(parts, " ")}
	if payload, ok := p["flow_action_payload"].(map[string]any); ok {
		if screen := str(payload, "screen"); screen != "" {
			lines = append(lines, "tela="+screen)
		}
		if data, ok := payload["data"]; ok {
			if b, err := json.Marshal(omitLongFlowValues(data)); err == nil && string(b) != "{}" && string(b) != "null" {
				d := string(b)
				if len([]rune(d)) > maxFlowDataChars {
					d = string([]rune(d)[:maxFlowDataChars]) + "…"
				}
				lines = append(lines, "dados="+d)
			}
		}
	}
	lines = append(lines, "(formulário WhatsApp Flow: abra com open_flow usando flow_id, flow_token, tela e dados acima, e responda tela a tela com submit_flow)")
	return strings.Join(lines, "\n")
}

// maxFlowValueChars caps each string inside the Flow data shown in the chat;
// longer values are base64 images (seat maps, banners) that only waste space.
const maxFlowValueChars = 500

func omitLongFlowValues(v any) any {
	switch t := v.(type) {
	case string:
		if n := len([]rune(t)); n > maxFlowValueChars {
			return fmt.Sprintf("<omitido: %d caracteres>", n)
		}
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = omitLongFlowValues(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = omitLongFlowValues(val)
		}
		return out
	}
	return v
}

// buildFlowReply builds the completion message a phone sends when the user
// submits a Flow: a native-flow response whose params carry the flow_token and
// the form fields. Fields come in ParamsJSON as a JSON object; the token comes
// in OptionID (or inside the fields).
func buildFlowReply(req InteractiveReplyRequest) (*waE2E.Message, error) {
	fields := map[string]any{}
	if strings.TrimSpace(req.ParamsJSON) != "" {
		if err := json.Unmarshal([]byte(req.ParamsJSON), &fields); err != nil {
			return nil, fmt.Errorf("params_json must be a JSON object with the form fields: %w", err)
		}
	}
	if req.OptionID != "" {
		fields["flow_token"] = req.OptionID
	}
	if tok, _ := fields["flow_token"].(string); tok == "" {
		return nil, fmt.Errorf("flow_token is required (option_id or params_json.flow_token)")
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	name := req.Name
	if name == "" {
		name = "galaxy_message"
	}
	body := req.Title
	if body == "" {
		body = "Enviado"
	}
	params := string(b)
	version := int32(3)
	return &waE2E.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{
		Body: &waE2E.InteractiveResponseMessage_Body{
			Text:   &body,
			Format: waE2E.InteractiveResponseMessage_Body_DEFAULT.Enum(),
		},
		InteractiveResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage_{
			NativeFlowResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage{
				Name:       &name,
				ParamsJSON: &params,
				Version:    &version,
			},
		},
		ContextInfo: replyContext(req),
	}}, nil
}

// flowDataQueryID is WhatsApp Web's persisted query WAWebGalaxyFlowsDrawerGetFlowDataQuery,
// sent over the w:mex IQ, which returns the Flow definition and endpoint metadata.
const flowDataQueryID = "40083220921276114"

// FlowDataRequest is the body of /api/flow/data. Variables are passed through
// as-is while the query shape is still being reverse engineered.
type FlowDataRequest struct {
	Variables json.RawMessage `json:"variables"`
}
