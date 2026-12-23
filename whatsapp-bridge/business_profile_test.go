package main

import (
	"errors"
	"reflect"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
)

func TestParseBusinessProfile(t *testing.T) {
	text := func(tag, value string) waBinary.Node { return waBinary.Node{Tag: tag, Content: []byte(value)} }
	resp := &waBinary.Node{Tag: "iq", Content: []waBinary.Node{{Tag: "business_profile", Content: []waBinary.Node{{Tag: "profile", Content: []waBinary.Node{
		text("address", "Rua A, 1"), text("description", "Presentes"), text("latitude", "-4.35"), text("longitude", "-39.31"),
		text("website", "https://loja.example"),
		{Tag: "categories", Content: []waBinary.Node{text("category", "Loja de presentes")}},
		{Tag: "business_hours", Attrs: waBinary.Attrs{"timezone": "America/Fortaleza"}, Content: []waBinary.Node{
			{Tag: "business_hours_config", Attrs: waBinary.Attrs{"day_of_week": "mon", "mode": "specific_hours", "open_time": "540", "close_time": "1080"}},
		}},
	}}}}}}
	got, err := parseBusinessProfileNode(resp)
	if err != nil {
		t.Fatal(err)
	}
	lat, lng := -4.35, -39.31
	want := businessProfile{Address: "Rua A, 1", Description: "Presentes", Websites: []string{"https://loja.example"},
		Categories: []string{"Loja de presentes"}, Latitude: &lat, Longitude: &lng,
		Hours: &businessHours{Timezone: "America/Fortaleza", Days: []businessHoursDay{{"mon", "specific_hours", 540, 1080}}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if _, err := parseBusinessProfileNode(&waBinary.Node{Tag: "iq"}); !errors.Is(err, errNoCatalogAccount) {
		t.Fatalf("got %v", err)
	}
}

func TestBusinessProfileChangesOnlyGivenFields(t *testing.T) {
	address := " Av. B, 2 "
	nodes, err := businessProfileChanges(businessProfileRequest{Address: &address, Hours: &businessHours{
		Timezone: "America/Fortaleza", Days: []businessHoursDay{{"sat", "specific_hours", 480, 720}, {"sun", "open_24h", 0, 0}}}})
	if err != nil {
		t.Fatal(err)
	}
	want := []waBinary.Node{
		{Tag: "address", Content: []byte("Av. B, 2")},
		{Tag: "business_hours", Attrs: waBinary.Attrs{"timezone": "America/Fortaleza"}, Content: []waBinary.Node{
			{Tag: "business_hours_config", Attrs: waBinary.Attrs{"day_of_week": "sat", "mode": "specific_hours", "open_time": "480", "close_time": "720"}},
			{Tag: "business_hours_config", Attrs: waBinary.Attrs{"day_of_week": "sun", "mode": "open_24h"}},
		}},
	}
	if !reflect.DeepEqual(nodes, want) {
		t.Fatalf("got %+v", nodes)
	}
}

func TestBusinessProfileRefusesInvalidInput(t *testing.T) {
	lat := 10.0
	hours := func(tz string, day businessHoursDay) *businessHours {
		return &businessHours{Timezone: tz, Days: []businessHoursDay{day}}
	}
	for name, req := range map[string]businessProfileRequest{
		"empty":         {},
		"half position": {Latitude: &lat},
		"website":       {Websites: &[]string{"loja"}},
		"timezone":      {Hours: hours("Nowhere/City", businessHoursDay{"mon", "open_24h", 0, 0})},
		"weekday":       {Hours: hours("America/Fortaleza", businessHoursDay{"seg", "open_24h", 0, 0})},
		"closing":       {Hours: hours("America/Fortaleza", businessHoursDay{"mon", "specific_hours", 600, 600})},
		"no days":       {Hours: &businessHours{Timezone: "America/Fortaleza"}},
	} {
		if _, err := businessProfileChanges(req); !errors.Is(err, errProfileInput) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}
