package main

import (
	"encoding/base64"
	"errors"
	"reflect"
	"strings"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

func catalogAnswer() *waBinary.Node {
	image := waBinary.Node{Tag: "image", Content: []waBinary.Node{
		textNode("request_image_url", "https://media.whatsapp.net/small"),
		textNode("original_image_url", "https://media.whatsapp.net/full"),
	}}
	product := waBinary.Node{Tag: "product", Attrs: waBinary.Attrs{"is_hidden": "true"}, Content: []waBinary.Node{
		textNode("id", "77"), textNode("name", "Bolsa"), textNode("description", "Grande"),
		textNode("price", "168900"), textNode("currency", "BRL"), textNode("retailer_id", "p06"),
		{Tag: "status_info", Content: []waBinary.Node{textNode("status", "APPROVED")}},
		{Tag: "media", Content: []waBinary.Node{image}},
	}}
	return &waBinary.Node{Tag: "iq", Content: []waBinary.Node{{Tag: "product_catalog", Content: []waBinary.Node{
		product, {Tag: "paging", Content: []waBinary.Node{textNode("after", "next-page")}},
	}}}}
}

func TestParseCatalogPage(t *testing.T) {
	products, next, err := parseCatalogPage(catalogAnswer())
	if err != nil || next != "next-page" || len(products) != 1 {
		t.Fatalf("got %v %q %v", products, next, err)
	}
	want := catalogProduct{ID: "77", Name: "Bolsa", Description: "Grande", Price1000: 168900, Currency: "BRL",
		RetailerID: "p06", Hidden: true, Status: "APPROVED", Images: []catalogImage{{URL: "https://media.whatsapp.net/full"}}}
	if !reflect.DeepEqual(products[0], want) {
		t.Fatalf("got %+v", products[0])
	}
	if _, _, err := parseCatalogPage(&waBinary.Node{Tag: "iq"}); err == nil {
		t.Fatal("an answer without a catalog must fail instead of looking empty")
	}
}

func TestEditKeepsFieldsThatWereNotSent(t *testing.T) {
	products, _, _ := parseCatalogPage(catalogAnswer())
	price := int64(179900)
	got, err := mergeCatalogProduct(products[0], catalogProductRequest{ID: "77", Price1000: &price})
	if err != nil {
		t.Fatal(err)
	}
	want := products[0]
	want.Price1000 = price
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	again := parseCatalogProduct(catalogProductNode(got))
	if again.ID != "77" || again.Name != "Bolsa" || again.Price1000 != price || !again.Hidden || again.RetailerID != "p06" {
		t.Fatalf("node lost fields: %+v", again)
	}
}

func TestCatalogProductIsValidated(t *testing.T) {
	name, negative := "Bolsa", int64(-1)
	images := []catalogImage{{URL: "https://media.whatsapp.net/x"}}
	for _, req := range []catalogProductRequest{
		{Images: &images}, {Name: &name}, {Name: &name, Images: &images, Price1000: &negative},
	} {
		if _, err := mergeCatalogProduct(catalogProduct{}, req); !errors.Is(err, errCatalogInput) {
			t.Fatalf("%+v must be refused, got %v", req, err)
		}
	}
	got, err := mergeCatalogProduct(catalogProduct{}, catalogProductRequest{Name: &name, Images: &images})
	if err != nil || got.Currency != "BRL" {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestCatalogImagesComeFromWhatsAppOrJPEG(t *testing.T) {
	for link, want := range map[string]bool{
		"https://media-gru1-1.cdn.whatsapp.net/v/x.jpg": true, "http://mmg.whatsapp.net/x": false,
		"https://evil.example/whatsapp.net": false, "https://evilwhatsapp.net/x": false, "https://a@mmg.whatsapp.net/x": false,
	} {
		if isWhatsAppMediaURL(link) != want {
			t.Fatalf("%s: want %v", link, want)
		}
	}
	jpeg := base64.StdEncoding.EncodeToString([]byte("\xff\xd8\xff\xe0rest"))
	if _, err := decodeCatalogImage(catalogImage{Base64: jpeg}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "***", base64.StdEncoding.EncodeToString([]byte("RIFF0000WEBPVP8 "))} {
		if _, err := decodeCatalogImage(catalogImage{Base64: bad}); !errors.Is(err, errCatalogInput) {
			t.Fatalf("%q must be refused, got %v", bad, err)
		}
	}
}

func TestCatalogRequestNodes(t *testing.T) {
	jid := types.NewJID("5585999", types.DefaultUserServer)
	first := catalogPageNode(jid, "")
	if _, ok := first.GetOptionalChildByTag("after"); ok || first.Attrs["jid"] != jid {
		t.Fatalf("first page %+v", first)
	}
	if childText(catalogPageNode(jid, "abc"), "after") != "abc" {
		t.Fatal("the next page needs the cursor")
	}
	deletion := catalogDeleteNode([]string{"1", "2"})
	if n := len(deletion.GetChildrenByTag("product")); n != 2 {
		t.Fatalf("got %d products", n)
	}
	target := catalogUploadURL("mmg.whatsapp.net", "a/b+c", []byte("x"))
	if !strings.HasPrefix(target, "https://mmg.whatsapp.net/product/image/") || !strings.Contains(target, "auth=a%2Fb%2Bc") {
		t.Fatalf("got %s", target)
	}
}
