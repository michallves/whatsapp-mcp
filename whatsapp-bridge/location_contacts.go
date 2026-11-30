package main

// Native location card and device contact list for the REST API.
//
//   POST /api/send-location  {recipient, latitude, longitude, name?, address?}
//   GET  /api/contacts       -> {success, contacts: [{jid, name, push_name, business_name}]}

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"
)

type sendLocationRequest struct {
	Recipient string  `json:"recipient"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Name      string  `json:"name,omitempty"`
	Address   string  `json:"address,omitempty"`
}

type simpleResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	ID      string `json:"id,omitempty"`
}

func validCoordinates(lat, lng float64) bool {
	return !math.IsNaN(lat) && !math.IsNaN(lng) && lat >= -90 && lat <= 90 && lng >= -180 && lng <= 180 &&
		!(lat == 0 && lng == 0)
}

func buildLocationMessage(req sendLocationRequest) *waProto.Message {
	loc := &waProto.LocationMessage{
		DegreesLatitude:  proto.Float64(req.Latitude),
		DegreesLongitude: proto.Float64(req.Longitude),
	}
	if name := strings.TrimSpace(req.Name); name != "" {
		loc.Name = proto.String(name)
	}
	if address := strings.TrimSpace(req.Address); address != "" {
		loc.Address = proto.String(address)
	}
	return &waProto.Message{LocationMessage: loc}
}

type contactItem struct {
	JID          string `json:"jid"`
	Name         string `json:"name,omitempty"`
	PushName     string `json:"push_name,omitempty"`
	BusinessName string `json:"business_name,omitempty"`
}

func registerLocationAndContactsEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client) {
	mux.HandleFunc("/api/send-location", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		reply := func(status int, resp simpleResponse) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(resp)
		}
		var req sendLocationRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			reply(http.StatusBadRequest, simpleResponse{Message: "Invalid request format"})
			return
		}
		if strings.TrimSpace(req.Recipient) == "" {
			reply(http.StatusBadRequest, simpleResponse{Message: "Recipient is required"})
			return
		}
		if !validCoordinates(req.Latitude, req.Longitude) {
			reply(http.StatusBadRequest, simpleResponse{Message: "latitude and longitude are required and must be valid"})
			return
		}
		if !client.IsConnected() {
			reply(http.StatusServiceUnavailable, simpleResponse{Message: "WhatsApp client is not connected. Please wait for reconnection."})
			return
		}
		if !sendGuard.allows(req.Recipient) {
			reply(http.StatusForbidden, simpleResponse{Message: "Recipient is not in the send allowlist"})
			return
		}
		jid, err := resolveRecipientJID(client, req.Recipient)
		if err != nil {
			reply(http.StatusBadRequest, simpleResponse{Message: fmt.Sprintf("Invalid recipient: %v", err)})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		resp, err := client.SendMessage(ctx, jid, buildLocationMessage(req))
		if err != nil {
			reply(http.StatusBadGateway, simpleResponse{Message: fmt.Sprintf("Error sending location: %v", err)})
			return
		}
		reply(http.StatusOK, simpleResponse{Success: true, Message: "Location sent", ID: resp.ID})
	}))

	mux.HandleFunc("/api/contacts", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		all, err := client.Store.Contacts.GetAllContacts(r.Context())
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "message": err.Error()})
			return
		}
		items := make([]contactItem, 0, len(all))
		for jid, c := range all {
			if !c.Found {
				continue
			}
			name := strings.TrimSpace(c.FullName)
			if name == "" {
				name = strings.TrimSpace(c.FirstName)
			}
			items = append(items, contactItem{
				JID: jid.String(), Name: name, PushName: c.PushName, BusinessName: c.BusinessName,
			})
		}
		sort.Slice(items, func(i, j int) bool { return items[i].JID < items[j].JID })
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "contacts": items})
	}))
}
