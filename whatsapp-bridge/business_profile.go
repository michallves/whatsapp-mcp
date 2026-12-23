package main

// WhatsApp Business profile of the connected account.
//
//   GET  /api/business-profile -> {success, profile}
//   POST /api/business-profile {address, description, email, websites, latitude, longitude, hours} -> {success, profile}
//        only the given fields change; the answer is the profile read again after the change

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

const (
	businessProfileTimeout = 40 * time.Second
	minutesInDay           = 24 * 60
	maxProfileText         = 512
	maxProfileWebsites     = 2
)

type businessHoursDay struct {
	Day   string `json:"day"`
	Mode  string `json:"mode"`
	Open  int    `json:"open"`
	Close int    `json:"close"`
}

type businessHours struct {
	Timezone string             `json:"timezone"`
	Days     []businessHoursDay `json:"days"`
}

type businessProfile struct {
	Address     string         `json:"address"`
	Description string         `json:"description"`
	Email       string         `json:"email"`
	Websites    []string       `json:"websites"`
	Categories  []string       `json:"categories"`
	Latitude    *float64       `json:"latitude"`
	Longitude   *float64       `json:"longitude"`
	Hours       *businessHours `json:"hours"`
}

type businessProfileRequest struct {
	Address     *string        `json:"address"`
	Description *string        `json:"description"`
	Email       *string        `json:"email"`
	Websites    *[]string      `json:"websites"`
	Latitude    *float64       `json:"latitude"`
	Longitude   *float64       `json:"longitude"`
	Hours       *businessHours `json:"hours"`
}

var businessWeekdays = map[string]bool{"sun": true, "mon": true, "tue": true, "wed": true, "thu": true, "fri": true, "sat": true}

func childNumber(n waBinary.Node, tag string) *float64 {
	value, err := strconv.ParseFloat(childText(n, tag), 64)
	if err != nil {
		return nil
	}
	return &value
}

func attrMinutes(n waBinary.Node, name string) int {
	minutes, _ := strconv.Atoi(fmt.Sprint(n.Attrs[name]))
	return minutes
}

func parseBusinessProfileNode(resp *waBinary.Node) (businessProfile, error) {
	profile, ok := resp.GetOptionalChildByTag("business_profile", "profile")
	if !ok {
		return businessProfile{}, errNoCatalogAccount
	}
	out := businessProfile{
		Address: childText(profile, "address"), Description: childText(profile, "description"), Email: childText(profile, "email"),
		Websites: []string{}, Categories: []string{},
		Latitude: childNumber(profile, "latitude"), Longitude: childNumber(profile, "longitude"),
	}
	for _, child := range profile.GetChildrenByTag("website") {
		if link, ok := child.Content.([]byte); ok && len(link) > 0 {
			out.Websites = append(out.Websites, string(link))
		}
	}
	categories := profile.GetChildByTag("categories")
	for _, child := range categories.GetChildrenByTag("category") {
		if name, ok := child.Content.([]byte); ok {
			out.Categories = append(out.Categories, string(name))
		}
	}
	if hours, ok := profile.GetOptionalChildByTag("business_hours"); ok {
		out.Hours = &businessHours{Timezone: fmt.Sprint(hours.Attrs["timezone"]), Days: []businessHoursDay{}}
		for _, day := range hours.GetChildrenByTag("business_hours_config") {
			out.Hours.Days = append(out.Hours.Days, businessHoursDay{
				Day: fmt.Sprint(day.Attrs["day_of_week"]), Mode: fmt.Sprint(day.Attrs["mode"]),
				Open: attrMinutes(day, "open_time"), Close: attrMinutes(day, "close_time"),
			})
		}
	}
	return out, nil
}

func invalidProfile(reason string) error { return fmt.Errorf("%w: %s", errProfileInput, reason) }

var errProfileInput = errors.New("invalid business profile")

func businessHoursNode(hours businessHours) (waBinary.Node, error) {
	if _, err := time.LoadLocation(hours.Timezone); err != nil || hours.Timezone == "" {
		return waBinary.Node{}, invalidProfile("unknown timezone")
	}
	if len(hours.Days) == 0 {
		return waBinary.Node{}, invalidProfile("at least one open day is required")
	}
	days := []waBinary.Node{}
	for _, day := range hours.Days {
		attrs := waBinary.Attrs{"day_of_week": day.Day, "mode": day.Mode}
		if !businessWeekdays[day.Day] {
			return waBinary.Node{}, invalidProfile("unknown weekday")
		}
		switch day.Mode {
		case "open_24h", "appointment_only":
		case "specific_hours":
			if day.Open < 0 || day.Close <= day.Open || day.Close > minutesInDay {
				return waBinary.Node{}, invalidProfile("opening time must come before closing time")
			}
			attrs["open_time"], attrs["close_time"] = strconv.Itoa(day.Open), strconv.Itoa(day.Close)
		default:
			return waBinary.Node{}, invalidProfile("unknown opening mode")
		}
		days = append(days, waBinary.Node{Tag: "business_hours_config", Attrs: attrs})
	}
	return waBinary.Node{Tag: "business_hours", Attrs: waBinary.Attrs{"timezone": hours.Timezone}, Content: days}, nil
}

func businessProfileChanges(req businessProfileRequest) ([]waBinary.Node, error) {
	nodes := []waBinary.Node{}
	add := func(tag, value string) { nodes = append(nodes, waBinary.Node{Tag: tag, Content: []byte(value)}) }
	for _, field := range []struct {
		tag   string
		value *string
	}{{"address", req.Address}, {"description", req.Description}, {"email", req.Email}} {
		if field.value == nil {
			continue
		}
		value := strings.TrimSpace(*field.value)
		if len([]rune(value)) > maxProfileText {
			return nil, invalidProfile(field.tag + " is too long")
		}
		add(field.tag, value)
	}
	if (req.Latitude == nil) != (req.Longitude == nil) {
		return nil, invalidProfile("latitude and longitude go together")
	}
	if req.Latitude != nil {
		if math.Abs(*req.Latitude) > 90 || math.Abs(*req.Longitude) > 180 {
			return nil, invalidProfile("invalid map position")
		}
		add("latitude", strconv.FormatFloat(*req.Latitude, 'f', -1, 64))
		add("longitude", strconv.FormatFloat(*req.Longitude, 'f', -1, 64))
	}
	if req.Websites != nil {
		if len(*req.Websites) > maxProfileWebsites {
			return nil, invalidProfile("at most two websites")
		}
		for _, link := range *req.Websites {
			if !strings.HasPrefix(link, "https://") && !strings.HasPrefix(link, "http://") {
				return nil, invalidProfile("a website starts with http:// or https://")
			}
			add("website", link)
		}
	}
	if req.Hours != nil {
		hours, err := businessHoursNode(*req.Hours)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, hours)
	}
	if len(nodes) == 0 {
		return nil, invalidProfile("nothing to change")
	}
	return nodes, nil
}

func businessProfileIQ(ctx context.Context, client *whatsmeow.Client, kind whatsmeow.DangerousInfoQueryType, content waBinary.Node) (*waBinary.Node, error) {
	return client.DangerousInternals().SendIQ(ctx, whatsmeow.DangerousInfoQuery{
		Namespace: "w:biz", Type: kind, To: types.ServerJID, Content: []waBinary.Node{content},
	})
}

func readBusinessProfile(ctx context.Context, client *whatsmeow.Client) (businessProfile, error) {
	own, err := ownCatalogJID(client)
	if err != nil {
		return businessProfile{}, err
	}
	resp, err := businessProfileIQ(ctx, client, "get", waBinary.Node{
		Tag: "business_profile", Attrs: waBinary.Attrs{"v": "244"},
		Content: []waBinary.Node{{Tag: "profile", Attrs: waBinary.Attrs{"jid": own}}},
	})
	if err != nil {
		return businessProfile{}, err
	}
	return parseBusinessProfileNode(resp)
}

func saveBusinessProfile(ctx context.Context, client *whatsmeow.Client, req businessProfileRequest) (businessProfile, error) {
	if _, err := ownCatalogJID(client); err != nil {
		return businessProfile{}, err
	}
	changes, err := businessProfileChanges(req)
	if err != nil {
		return businessProfile{}, err
	}
	if _, err := businessProfileIQ(ctx, client, "set", waBinary.Node{
		Tag: "business_profile", Attrs: waBinary.Attrs{"v": "3", "mutation_type": "delta"}, Content: changes,
	}); err != nil {
		return businessProfile{}, err
	}
	return readBusinessProfile(ctx, client)
}

func registerBusinessProfileEndpoint(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client) {
	mux.HandleFunc("/api/business-profile", auth(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), businessProfileTimeout)
		defer cancel()
		var profile businessProfile
		var err error
		if r.Method == http.MethodGet {
			profile, err = readBusinessProfile(ctx, client)
		} else {
			var req businessProfileRequest
			if !decodeCatalogRequest(w, r, &req) {
				return
			}
			profile, err = saveBusinessProfile(ctx, client, req)
		}
		if errors.Is(err, errProfileInput) {
			writeJSON(w, http.StatusBadRequest, richSendResult{Message: err.Error()})
			return
		}
		if err != nil {
			writeCatalogError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "profile": profile})
	}))
}
