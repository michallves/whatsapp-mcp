package main

import (
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
)

func carouselRequest() CarouselSendRequest {
	card := func(id, name string) CarouselCard {
		return CarouselCard{MediaPath: "/x/" + id + ".jpg", Body: name, Buttons: []ReplyButton{{ID: "item:" + id, Text: "Eu quero esse"}}}
	}
	return CarouselSendRequest{Body: "Olha os buquês", Cards: []CarouselCard{card("a", "Buquê A\nR$ 87"), card("b", "Buquê B\nR$ 99")}}
}

func TestCarouselKeepsOnePhotoAndOneIDPerCard(t *testing.T) {
	photos := []*waE2E.ImageMessage{{}, {}}
	msg, err := buildCarousel(carouselRequest(), photos)
	if err != nil {
		t.Fatal(err)
	}
	cards := msg.GetInteractiveMessage().GetCarouselMessage().GetCards()
	if len(cards) != 2 || cards[1].GetHeader().GetImageMessage() != photos[1] {
		t.Fatalf("cards %+v", cards)
	}
	if h := cards[0].GetHeader(); h.Title != nil || h.Subtitle != nil || !h.GetHasMediaAttachment() {
		t.Fatalf("an empty title hides the message on the iPhone: %+v", h)
	}
	if got := cards[1].GetNativeFlowMessage().GetButtons()[0].GetButtonParamsJSON(); got != `{"display_text":"Eu quero esse","id":"item:b"}` {
		t.Fatalf("params %s", got)
	}
}

func TestCarouselRejectsWhatTheAppWouldNotShow(t *testing.T) {
	bad := map[string]func(*CarouselSendRequest){
		"one card":    func(r *CarouselSendRequest) { r.Cards = r.Cards[:1] },
		"no body":     func(r *CarouselSendRequest) { r.Body = " " },
		"no photo":    func(r *CarouselSendRequest) { r.Cards[0].MediaPath = "" },
		"long text":   func(r *CarouselSendRequest) { r.Cards[0].Body = strings.Repeat("a", 161) },
		"repeated id": func(r *CarouselSendRequest) { r.Cards[1].Buttons = r.Cards[0].Buttons },
		"button count": func(r *CarouselSendRequest) {
			r.Cards[1].Buttons = append(r.Cards[1].Buttons, ReplyButton{ID: "z", Text: "Ver"})
		},
	}
	for name, change := range bad {
		req := carouselRequest()
		change(&req)
		if err := validateCarousel(req); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestCatalogLinkCard(t *testing.T) {
	msg, text, err := buildCatalogLink(CatalogLinkRequest{Phone: "5585999990000", Text: "Nosso catálogo", Title: "Loja"}, []byte{1})
	if err != nil {
		t.Fatal(err)
	}
	link := msg.GetExtendedTextMessage()
	if link.GetMatchedText() != "https://wa.me/c/5585999990000" || !strings.Contains(link.GetText(), link.GetMatchedText()) || text != link.GetText() {
		t.Fatalf("link %+v", link)
	}
	if link.Description != nil || len(link.GetJPEGThumbnail()) != 1 {
		t.Fatalf("preview %+v", link)
	}
	if _, _, err := buildCatalogLink(CatalogLinkRequest{Phone: "85 9999"}, nil); err == nil {
		t.Fatal("bad phone accepted")
	}
}
