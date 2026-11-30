package main

import "testing"

func TestValidCoordinates(t *testing.T) {
	cases := []struct {
		lat, lng float64
		ok       bool
	}{
		{-3.73, -38.52, true},
		{0, 0, false},
		{91, 10, false},
		{10, 181, false},
		{-90, 180, true},
	}
	for _, c := range cases {
		if got := validCoordinates(c.lat, c.lng); got != c.ok {
			t.Errorf("validCoordinates(%v, %v) = %v, want %v", c.lat, c.lng, got, c.ok)
		}
	}
}

func TestBuildLocationMessage(t *testing.T) {
	m := buildLocationMessage(sendLocationRequest{Latitude: -3.73, Longitude: -38.52, Name: " Loja ", Address: ""})
	loc := m.GetLocationMessage()
	if loc == nil || loc.GetDegreesLatitude() != -3.73 || loc.GetDegreesLongitude() != -38.52 {
		t.Fatalf("bad location: %+v", loc)
	}
	if loc.GetName() != "Loja" || loc.Address != nil {
		t.Fatalf("name/address not normalised: %q %v", loc.GetName(), loc.Address)
	}
}
