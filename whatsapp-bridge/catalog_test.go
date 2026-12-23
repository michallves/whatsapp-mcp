package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const catalogAnswer = `{"data":{"root":{"product_catalog":{"products":[{"id":"77","retailer_id":"p06","is_hidden":true,
	"name":"Bolsa","description":"Grande","url":null,"currency":"BRL","price":"168900","sale_price":{"price":"150000"},
	"status_info":{"status":"APPROVED"},"media":{"images":[{"original_image_url":"https://mmg.whatsapp.net/full",
	"request_image_url":"https://mmg.whatsapp.net/small"}]}}],"paging":{"after":"next-page"}}}}}`

func parsedCatalog(t *testing.T) ([]catalogProduct, string) {
	t.Helper()
	data, err := parseGraphQLAnswer(200, []byte(catalogAnswer))
	if err != nil {
		t.Fatal(err)
	}
	products, next, err := parseCatalogPage(data, "root")
	if err != nil || len(products) != 1 {
		t.Fatalf("got %v %v", products, err)
	}
	return products, next
}

func TestParseCatalogPage(t *testing.T) {
	products, next := parsedCatalog(t)
	want := catalogProduct{ID: "77", Name: "Bolsa", Description: "Grande", Price1000: 168900, SalePrice1000: 150000, Currency: "BRL",
		RetailerID: "p06", Hidden: true, Status: "APPROVED", Images: []catalogImage{{URL: "https://mmg.whatsapp.net/full"}}}
	if next != "next-page" || !reflect.DeepEqual(products[0], want) {
		t.Fatalf("got %q %+v", next, products[0])
	}
	if _, _, err := parseCatalogPage(map[string]json.RawMessage{}, "root"); err == nil {
		t.Fatal("an answer without a catalog must fail instead of looking empty")
	}
	empty, _, err := parseCatalogPage(map[string]json.RawMessage{"root": []byte(`{"product_catalog":null}`)}, "root")
	if err != nil || len(empty) != 0 {
		t.Fatalf("a store without products is empty, got %v %v", empty, err)
	}
}

func TestReadCatalogFollowsPages(t *testing.T) {
	seen := []string{}
	products, truncated, err := readCatalogPages("root", func(after string) (map[string]json.RawMessage, error) {
		seen = append(seen, after)
		if after == "" {
			return parseGraphQLAnswer(200, []byte(catalogAnswer))
		}
		return map[string]json.RawMessage{"root": []byte(`{"product_catalog":{"products":[{"id":"78","price":1000}]}}`)}, nil
	})
	if err != nil || truncated || len(products) != 2 || products[1].Price1000 != 1000 {
		t.Fatalf("got %+v %v %v", products, truncated, err)
	}
	if !reflect.DeepEqual(seen, []string{"", "next-page"}) {
		t.Fatalf("pages %v", seen)
	}
}

func TestEditKeepsFieldsThatWereNotSent(t *testing.T) {
	products, _ := parsedCatalog(t)
	price := int64(179900)
	got, err := mergeCatalogProduct(products[0], catalogProductRequest{ID: "77", Price1000: &price})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"name": "Bolsa", "description": "Grande", "retailer_id": "p06", "is_hidden": true, "price": "179900",
		"currency": "BRL", "media": map[string]any{"image": []map[string]string{{"url": "https://mmg.whatsapp.net/full"}}}}
	if info := catalogProductInfo(got); !reflect.DeepEqual(info, want) {
		t.Fatalf("got %+v", info)
	}
}

func TestGraphQLErrors(t *testing.T) {
	for raw, denied := range map[string]bool{
		`{"error":{"message":"expired","code":190}}`:          true,
		`{"data":{},"errors":[{"message":"bad","code":400}]}`: true,
		`{"data":{},"errors":[{"message":"bad","code":100}]}`: false,
		`{"data":null}`: false, `not json`: false,
	} {
		_, err := parseGraphQLAnswer(200, []byte(raw))
		if err == nil || errors.Is(err, errCatalogTokenDenied) != denied {
			t.Fatalf("%s: got %v", raw, err)
		}
	}
	if _, err := parseGraphQLAnswer(403, nil); !errors.Is(err, errCatalogTokenDenied) {
		t.Fatalf("got %v", err)
	}
}

type captureLog struct{ lines *[]string }

func (c captureLog) add(msg string, args ...interface{}) {
	*c.lines = append(*c.lines, fmt.Sprintf(msg, args...))
}
func (c captureLog) Warnf(msg string, args ...interface{})  { c.add(msg, args...) }
func (c captureLog) Errorf(msg string, args ...interface{}) { c.add(msg, args...) }
func (c captureLog) Infof(msg string, args ...interface{})  { c.add(msg, args...) }
func (c captureLog) Debugf(msg string, args ...interface{}) { c.add(msg, args...) }
func (c captureLog) Sub(string) waLog.Logger                { return c }

func TestCatalogSecretsStayOutOfTheLog(t *testing.T) {
	lines := []string{}
	inbox := &nonceInbox{}
	log := businessSecretLogger{Logger: captureLog{&lines}, inbox: inbox}.Sub("Recv")
	secret := func(tag string) waBinary.Node { return waBinary.Node{Tag: tag, Content: []byte("s3cret")} }
	push := &waBinary.Node{Tag: "notification", Content: []waBinary.Node{secret("wa_ad_account_nonce")}}

	log.Debugf("%s", push)
	waiting := inbox.open()
	log.Debugf("%s", push)
	log.Debugf("%s", push)
	log.Debugf("%s", &waBinary.Node{Tag: "iq", Content: []waBinary.Node{secret("access_token")}})
	log.Debugf("%s", waBinary.Node{Tag: "iq", Content: []waBinary.Node{{Tag: "parameters", Content: []waBinary.Node{secret("code")}}}})
	log.Debugf("%s", &waBinary.Node{Tag: "receipt"})
	if got := <-waiting; got != "s3cret" {
		t.Fatalf("nonce %q", got)
	}
	all := strings.Join(lines, "|")
	if strings.Contains(all, "s3cret") || strings.Contains(all, "czNjcmV0") || strings.Contains(all, "733363726574") {
		t.Fatalf("secret in the log: %s", all)
	}
	if !strings.Contains(all, "<receipt") {
		t.Fatal("other nodes must still be logged")
	}
}

func TestCatalogTokenIsReusedUntilRefused(t *testing.T) {
	cache, fetched := catalogTokenCache{}, 0
	fetch := func() (catalogToken, error) {
		fetched++
		return catalogToken{value: strconv.Itoa(fetched), actorID: "1"}, nil
	}
	first, _ := cache.get(fetch)
	again, _ := cache.get(fetch)
	cache.drop(catalogToken{value: "old"})
	kept, _ := cache.get(fetch)
	cache.drop(first)
	renewed, _ := cache.get(fetch)
	if again != first || kept != first || renewed.value != "2" {
		t.Fatalf("got %v %v %v %v", first, again, kept, renewed)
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

func TestCatalogPageVariables(t *testing.T) {
	jid := types.NewJID("5585999", types.DefaultUserServer)
	page := func(after string, owner bool) map[string]any {
		return catalogPageVariables(jid, after, owner)["request"].(map[string]any)
	}
	public := page("", false)["product_catalog"].(map[string]any)
	if _, ok := public["after"]; ok || public["jid"] != "5585999@s.whatsapp.net" || public["allow_shop_source"] != "ALLOWSHOPSOURCE_TRUE" {
		t.Fatalf("public page %+v", public)
	}
	owner := page("abc", true)
	if owner["platform"] != "WEB" || owner["product_catalog"].(map[string]any)["after"] != "abc" {
		t.Fatalf("owner page %+v", owner)
	}
	target := catalogUploadURL("mmg.whatsapp.net", "a/b+c", []byte("x"))
	if !strings.HasPrefix(target, "https://mmg.whatsapp.net/product/image/") || !strings.Contains(target, "auth=a%2Fb%2Bc") {
		t.Fatalf("got %s", target)
	}
}
